// Package signaling implements the JSON-over-WebSocket signaling protocol v1
// defined in docs/adr/ADR-001-signaling-protocol.md.
package signaling

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// ProtoVersion is the signaling protocol version implemented here.
const ProtoVersion = 1

// MaxMessageBytes caps a single envelope on the wire.
const MaxMessageBytes = 1 << 20 // 1 MiB

// HelloTimeout bounds how long the server waits for the first hello.
// It is a variable so tests can shorten it.
var HelloTimeout = 10 * time.Second

// Message types (client → server and server → client).
const (
	TypeHello   = "hello"
	TypeWelcome = "welcome"
	TypeAuth    = "auth"
	TypeOffer   = "offer"
	TypeAnswer  = "answer"
	TypeICE     = "ice"
	TypeBye     = "bye"
	TypeCtrl    = "ctrl"
	TypeRelay   = "relay"
	TypeError   = "error"
)

// Session transports (ADR-010). The default ("", "p2p") is peer-to-peer
// WebRTC with host candidates (M1 is LAN-only); "relay" pulls the media
// through the hub for topologies where ICE cannot connect (VPN, NAT) —
// the same fallback RustDesk uses with its relay servers.
const (
	TransportP2P   = ""
	TransportRelay = "relay"
)

// Roles announced in hello payloads.
const (
	RoleHost       = "host"
	RoleController = "controller"
)

// Error codes (ADR-001).
const (
	CodeBadPayload         = "bad-payload"
	CodeUnknownType        = "unknown-type"
	CodeUnsupportedVersion = "unsupported-version"
	CodeNotRegistered      = "not-registered"
	CodePeerOffline        = "peer-offline"
	CodeDeviceConflict     = "device-conflict"
	CodeBadAuth            = "bad-auth"
)

// Envelope is the outer frame of every message.
type Envelope struct {
	V       int             `json:"v"`
	Type    string          `json:"type"`
	ID      string          `json:"id,omitempty"`
	From    string          `json:"from,omitempty"`
	To      string          `json:"to,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// HelloPayload is sent by clients as the first message of a connection.
type HelloPayload struct {
	Role     string `json:"role"`
	DeviceID string `json:"device_id"`
	Name     string `json:"name,omitempty"`
	Platform string `json:"platform,omitempty"`
	// Mode is the host's device mode (ADR-004): "managed" or "assisted".
	// Empty means assisted (the conservative default).
	Mode string `json:"mode,omitempty"`
	// PubKey is the host's Ed25519 public key, base64 (raw 32 bytes).
	// Required for hosts (ADR-005); controllers must not send it.
	PubKey string `json:"pubkey,omitempty"`
	Proto  int    `json:"proto"`
}

// Device modes for hosts (ADR-004). Assisted hosts may have a person at
// the console; their capabilities must be consent-gated.
const (
	ModeManaged  = "managed"
	ModeAssisted = "assisted"
)

// ValidMode reports whether s is an accepted hello mode value.
func ValidMode(s string) bool {
	return s == "" || s == ModeManaged || s == ModeAssisted
}

// WelcomePayload is the server's reply to hello. Known hosts get a
// challenge to sign (ADR-005); first-use hosts (TOFU) get none.
type WelcomePayload struct {
	DeviceID  string      `json:"device_id"`
	Proto     int         `json:"proto"`
	Server    string      `json:"server"`
	ICE       []ICEServer `json:"ice"`
	Challenge string      `json:"challenge,omitempty"` // hex, sign me
}

// authPrefix domain-separates device-authentication signatures so they can
// never be replayed into another protocol.
const authPrefix = "openrelay/auth\x00"

// AuthMessage builds the exact byte string hosts sign for a challenge.
func AuthMessage(deviceID, nonceHex string) []byte {
	return []byte(authPrefix + deviceID + ":" + nonceHex)
}

// AuthPayload is the host's reply to a welcome carrying a challenge
// (ADR-005): the challenge echoed back plus the Ed25519 signature over
// AuthMessage(deviceID, nonce).
type AuthPayload struct {
	Nonce string `json:"nonce"`
	Sig   string `json:"sig"`
}

// ICEServer describes one STUN/TURN server. TURN entries carry ephemeral
// credentials minted per connection (empty in M0).
type ICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// ErrorPayload explains a rejected message. To mirrors the To of the
// rejected envelope when there was one, so a unicast sender can tell
// which peer vanished (ADR-010: the host ends a relay session on the
// first peer-offline for its controller).
type ErrorPayload struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
	To      string `json:"to,omitempty"`
}

// OfferPayload is sent by a controller to a host to start a media session
// (ADR-003). The password is verified host-side against the stored
// argon2id hash and never persists anywhere but the host's memory
// (ADR-005); M1/M2 called this field "pin". Transport selects the media
// path: "" (p2p) carries the WebRTC offer SDP; "relay" skips WebRTC
// entirely (SDP empty) and streams through the hub (ADR-010).
type OfferPayload struct {
	SDP       string `json:"sdp"`
	Password  string `json:"password,omitempty"`
	Transport string `json:"transport,omitempty"`
}

// AnswerPayload is the host's reply to a valid offer. For a relay offer
// (ADR-010) SDP is empty and Transport is "relay"; the frames follow as
// relay envelopes.
type AnswerPayload struct {
	SDP       string `json:"sdp"`
	Transport string `json:"transport,omitempty"`
}

// RelayPayload carries one media message through the hub for relay
// sessions (ADR-010). Agent → controller: Data holds one base64 frame
// chunk ([u32 seq][u8 flags][u16 idx][u16 count][u16 len] + payload,
// ADR-003) and Text carries cursor JSON; controller → agent: Text
// carries input events and §5 action envelopes — byte-identical to the
// or1 text frames of the p2p path.
type RelayPayload struct {
	Text string `json:"text,omitempty"`
	Data string `json:"data,omitempty"`
}

// ICESignalPayload carries one trickled ICE candidate as its SDP string.
type ICESignalPayload struct {
	Candidate string `json:"candidate"`
}

// CtrlPayload carries application-level control events on the relayed ctrl
// type (ADR-001). Events so far: "session-denied".
type CtrlPayload struct {
	Event  string `json:"event"`
	Reason string `json:"reason,omitempty"`
}

// Control event names.
const (
	CtrlEventSessionDenied = "session-denied"
)

var deviceIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ErrBadEnvelope marks a structurally invalid envelope or missing payload.
var ErrBadEnvelope = errors.New("invalid envelope")

// ValidateHello checks role, device id, protocol version, and the host
// public key binding (ADR-005): the device id must be derived from the
// presented key, so a hello can never claim an id it cannot prove.
func ValidateHello(h *HelloPayload) error {
	if h.Role != RoleHost && h.Role != RoleController {
		return fmt.Errorf("role %q must be %q or %q", h.Role, RoleHost, RoleController)
	}
	if !deviceIDRe.MatchString(h.DeviceID) {
		return errors.New("device_id must be 32 lowercase hex chars")
	}
	if h.Proto != ProtoVersion {
		return fmt.Errorf("proto %d must equal supported version %d", h.Proto, ProtoVersion)
	}
	if !ValidMode(h.Mode) {
		return fmt.Errorf("mode %q must be %q or %q", h.Mode, ModeManaged, ModeAssisted)
	}
	switch h.Role {
	case RoleHost:
		pub, err := base64.StdEncoding.DecodeString(h.PubKey)
		if err != nil {
			return fmt.Errorf("bad host pubkey: %w", err)
		}
		if len(pub) != ed25519.PublicKeySize {
			return fmt.Errorf("host pubkey must be %d bytes, got %d", ed25519.PublicKeySize, len(pub))
		}
		sum := sha256.Sum256(pub)
		if got := hex.EncodeToString(sum[:16]); got != h.DeviceID {
			return errors.New("device_id does not match pubkey (sha256(pub)[:16])")
		}
	case RoleController:
		if h.PubKey != "" {
			return errors.New("controllers must not send pubkey")
		}
	}
	return nil
}

// DecodePayload unmarshals the envelope payload into dst.
func DecodePayload(e *Envelope, dst any) error {
	if e == nil || len(e.Payload) == 0 {
		return ErrBadEnvelope
	}
	return json.Unmarshal(e.Payload, dst)
}

// MustPayload marshals v into a raw payload. It is only called with
// package-local structs whose marshalling cannot fail.
func MustPayload(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
