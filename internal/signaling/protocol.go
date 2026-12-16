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

	"openrelay/internal/wol"
)

// ProtoVersion is the signaling protocol version implemented here.
// Version 2 adds binary relay frames (raw media bytes instead of the
// base64 JSON envelopes); hello/welcome negotiate it — a version 1 peer
// keeps working unchanged, and the hub bridges the two on relay media.
const ProtoVersion = 2

// MinProtoVersion is the oldest peer protocol this build talks to.
const MinProtoVersion = 1

// Binary relay frames (protocol 2): raw WS binary frames carrying relay
// media chunks, replacing the base64 JSON envelopes on the hottest path
// (agent → controller video, ADR-010). Layout:
//
//	[0]      frame version (BinaryRelayVersion)
//	[1]      flags, reserved (0)
//	[2..17]  peer device id, raw 16 bytes (the 32-hex id decoded)
//	[18..]   payload, verbatim relay chunk bytes
//
// The hub reads the destination from the header on the way in and
// rewrites it to the sender's id on the way out, so the receiver learns
// the peer without an envelope. A v1 receiver gets the payload wrapped
// in the classic JSON relay envelope instead.
const (
	BinaryRelayVersion = 1
	BinaryRelayHeader  = 18
)

// EncodeBinaryRelay builds one binary relay frame addressed to deviceID.
func EncodeBinaryRelay(deviceID string, payload []byte) ([]byte, error) {
	dst, err := decodeDeviceID(deviceID)
	if err != nil {
		return nil, err
	}
	frame := make([]byte, BinaryRelayHeader+len(payload))
	frame[0] = BinaryRelayVersion
	frame[1] = 0 // flags, reserved
	copy(frame[2:], dst)
	copy(frame[BinaryRelayHeader:], payload)
	return frame, nil
}

// EncodeChanRelay builds one chan-flagged binary relay frame (ADR-010
// amendment 3): the tunnel carries side-channel bytes — file chunks,
// terminal output — with a leading channel tag in the payload.
func EncodeChanRelay(deviceID, ch string, payload []byte) ([]byte, error) {
	if len(ch) != 1 {
		return nil, fmt.Errorf("chan tag must be one byte")
	}
	dst, err := decodeDeviceID(deviceID)
	if err != nil {
		return nil, err
	}
	frame := make([]byte, BinaryRelayHeader+1+len(payload))
	frame[0] = BinaryRelayVersion
	frame[1] = ChanFlag
	copy(frame[2:], dst)
	frame[BinaryRelayHeader] = ch[0]
	copy(frame[BinaryRelayHeader+1:], payload)
	return frame, nil
}

// DecodeBinaryRelay parses one binary relay frame into the peer device
// id (hex) and the payload slice (aliased into frame — copy if it must
// outlive it).
func DecodeBinaryRelay(frame []byte) (string, []byte, error) {
	if len(frame) < BinaryRelayHeader {
		return "", nil, fmt.Errorf("binary relay frame too short: %d", len(frame))
	}
	if frame[0] != BinaryRelayVersion {
		return "", nil, fmt.Errorf("binary relay frame version %d", frame[0])
	}
	id := hex.EncodeToString(frame[2:BinaryRelayHeader])
	return id, frame[BinaryRelayHeader:], nil
}

// decodeDeviceID converts the 32-hex device id to its raw 16 bytes.
func decodeDeviceID(id string) ([]byte, error) {
	if !deviceIDRe.MatchString(id) {
		return nil, fmt.Errorf("device id %q is not 32 hex chars", id)
	}
	return hex.DecodeString(id)
}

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
	// TypeReport is hub-consumed (never relayed): the agent reports a
	// finished session for the audit trail. Gated by the welcome
	// "reports" capability so an old hub never sees the type at all.
	TypeReport = "report"
	// TypePreview is hub-consumed (never relayed): an admin-plane
	// request/response pair for a device-list thumbnail. The hub sends
	// an empty preview envelope with a request id; the agent answers on
	// the same connection with the tiny JPEG (or an error) referencing
	// the id in "to". Unknown to old agents — they just log it and the
	// request times out.
	TypePreview = "preview"
)

// PreviewPayload answers a thumbnail request: Data is one base64 JPEG
// (240 px wide, q40) or Error says why there is none.
type PreviewPayload struct {
	Data  string `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

// ReportKind is the payload kind marker of a session report.
const ReportKind = "session-report"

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
	// WoLMAC is the host's primary interface MAC (12 hex chars) for
	// Wake-on-LAN: the admin plane broadcasts the magic packet on the
	// hub's LAN. Optional; controllers don't send it.
	WoLMAC string `json:"wol_mac,omitempty"`
	// Token is the controller access capability (ADR-012): a bearer
	// token minted by the hub's admin secret via /api/controller-auth —
	// one admin TOTP code per browser per month replaces the per-device
	// view password. Hosts authenticate with device keys instead.
	Token string `json:"token,omitempty"`
	// Sessions lists the host's interactive OS login sessions (session
	// targeting): who is logged on where, so the controller can offer
	// "view this user's session" instead of always the console. Empty
	// on non-Windows hosts and when nothing is enumerable; refreshed
	// on every reconnect.
	Sessions []LoginSession `json:"sessions,omitempty"`
}

// LoginSession describes one interactive OS session on the host. ID is
// the stable-per-boot key the controller echoes back in an offer's
// session field; the zero value / empty string means "the host's
// default view" (the console), which keeps old offers valid.
type LoginSession struct {
	ID    string `json:"id"`
	User  string `json:"user,omitempty"`  // DOMAIN\user, "" at the logon screen
	State string `json:"state,omitempty"` // active|disconnected|...
	Name  string `json:"name,omitempty"`  // station name ("Console", "RDP-Tcp#3")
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
	// Reports is the session-audit capability (ADR-008 follow-up): when
	// true the hub consumes "report" envelopes, and the agent may send
	// one per finished session. Old hubs leave it false; agents then
	// stay silent (unknown types would drop the connection).
	Reports bool `json:"reports,omitempty"`
}

// authPrefix domain-separates device-authentication signatures so they can
// never be replayed into another protocol.
const authPrefix = "openrelay/auth\x00"

// SessionReportPayload is the agent's account of one finished session,
// sent hub-ward as a "report" envelope when the welcome announced the
// capability. The agent is the single writer: it knows duration, input
// counts, and relay bytes; the hub only persists what it receives.
// Identity is enforced server-side: Device must equal the reporter's
// authenticated device id.
type SessionReportPayload struct {
	Kind       string `json:"kind"` // always ReportKind ("session-report")
	Device     string `json:"device"`
	Controller string `json:"controller"`
	Transport  string `json:"transport,omitempty"` // "" / "p2p" / "relay"
	StartedAt  int64  `json:"started_at"`          // unix seconds
	EndedAt    int64  `json:"ended_at"`            // unix seconds
	DurationMS int64  `json:"duration_ms"`
	// BytesTX is outbound media bytes; -1 (or 0 with no relay) means
	// unknown — p2p media bypasses the hub and the agent does not
	// count it.
	BytesTX     int64 `json:"bytes_tx"`
	InputEvents int64 `json:"input_events"`
	InputBad    int64 `json:"input_bad"`
	Actions     int64 `json:"actions"`
	Transfers   int64 `json:"transfers"`
	Terms       int64 `json:"terms"`
	Audios      int64 `json:"audios"`
}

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
	// Display selects which host display to capture (0 = first/primary,
	// the historical default). Out-of-range values deny the session.
	Display int `json:"display,omitempty"`
	// Session targets a specific interactive login session (session
	// targeting): a login-session id from the host's hello. Empty means
	// the host default (the console) — every pre-sessions offer stays
	// valid, and old hosts deny an explicit session as unknown.
	Session string `json:"session,omitempty"`
}

// DisplayInfo describes one host display for the controller's display
// selector: enumeration index plus desktop-coordinate bounds (the
// aspect follows the stream frames anyway).
type DisplayInfo struct {
	Index   int  `json:"i"`
	X       int  `json:"x,omitempty"`
	Y       int  `json:"y,omitempty"`
	W       int  `json:"w"`
	H       int  `json:"h"`
	Primary bool `json:"primary,omitempty"`
}

// AnswerPayload is the host's reply to a valid offer. For a relay offer
// (ADR-010) SDP is empty and Transport is "relay"; the frames follow as
// relay envelopes. Displays lists the host's monitors (selector data)
// and Display echoes the display actually captured — the authoritative
// answer to a selector choice.
type AnswerPayload struct {
	SDP       string        `json:"sdp"`
	Transport string        `json:"transport,omitempty"`
	Display   int           `json:"display,omitempty"`
	Displays  []DisplayInfo `json:"displays,omitempty"`
}

// RelayPayload carries one media message through the hub for relay
// sessions (ADR-010). Agent → controller: Data holds one base64 frame
// chunk ([u32 seq][u8 flags][u16 idx][u16 count][u16 len] + payload,
// ADR-003) and Text carries cursor JSON; controller → agent: Text
// carries input events and §5 action envelopes — byte-identical to the
// or1 text frames of the p2p path.
// Ch (ADR-010 amendment 3, channel tunneling) tags the payload with a
// side-channel: Text then carries that channel's own JSON protocol
// verbatim. Empty for plain relay media/input.
type RelayPayload struct {
	Text string `json:"text,omitempty"`
	Data string `json:"data,omitempty"`
	Ch   string `json:"ch,omitempty"`
}

// ChanFlags marks a binary relay frame as side-channel data: the payload
// is [u8 chan tag][bytes] — files 'f', terminal 't', audio 'a'. Plain
// media frames keep flags 0. The hub never inspects the byte; the flag
// is what lets receivers tell tunnel data from media chunks.
const ChanFlag = 1

// Channel tags carried in ChanFlag frames and RelayPayload.Ch.
const (
	ChanFiles = "f"
	ChanTerm  = "t"
	ChanAudio = "a"
)

// ICESignalPayload carries one trickled ICE candidate as its SDP string.
type ICESignalPayload struct {
	Candidate string `json:"candidate"`
}

// CtrlPayload carries application-level control events on the relayed ctrl
// type (ADR-001). Events so far: "session-denied", "session-ended"
// (host-side lifetime limits: reason "max-duration" or "idle"),
// "kick-session" (admin → host, ADR-008 flow: end the active view
// session, keep the agent connected).
type CtrlPayload struct {
	Event  string `json:"event"`
	Reason string `json:"reason,omitempty"`
	// Display rides the "display" event: the display the host now
	// captures (a switch request was accepted), or -1 semantics are
	// avoided — a failed request does NOT send the event, the denial
	// goes to Reason ("no-display") with the requested Display.
	Display int `json:"display,omitempty"`
}

// Control event names.
const (
	CtrlEventSessionDenied = "session-denied"
	CtrlEventSessionEnded  = "session-ended"
	CtrlEventKickSession   = "kick-session"
	CtrlEventDisplay       = "display"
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
	// Protocol negotiation (binary relay framing): a peer announces the
	// newest version it speaks; anything between MinProtoVersion and
	// ProtoVersion is accepted, so version 1 peers keep connecting.
	if h.Proto < MinProtoVersion || h.Proto > ProtoVersion {
		return fmt.Errorf("proto %d not supported, want %d..%d", h.Proto, MinProtoVersion, ProtoVersion)
	}
	if !ValidMode(h.Mode) {
		return fmt.Errorf("mode %q must be %q or %q", h.Mode, ModeManaged, ModeAssisted)
	}
	if h.WoLMAC != "" && !wol.ValidMAC(h.WoLMAC) {
		return errors.New("wol_mac must be 12 hex chars")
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
		if h.WoLMAC != "" {
			return errors.New("controllers must not send wol_mac")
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
