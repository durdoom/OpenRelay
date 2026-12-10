// Package signaling implements the JSON-over-WebSocket signaling protocol v1
// defined in docs/adr/ADR-001-signaling-protocol.md.
package signaling

import (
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
	TypeOffer   = "offer"
	TypeAnswer  = "answer"
	TypeICE     = "ice"
	TypeBye     = "bye"
	TypeCtrl    = "ctrl"
	TypeError   = "error"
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
	Mode  string `json:"mode,omitempty"`
	Proto int    `json:"proto"`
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

// WelcomePayload is the server's reply to hello.
type WelcomePayload struct {
	DeviceID string      `json:"device_id"`
	Proto    int         `json:"proto"`
	Server   string      `json:"server"`
	ICE      []ICEServer `json:"ice"`
}

// ICEServer describes one STUN/TURN server. TURN entries carry ephemeral
// credentials minted per connection (empty in M0).
type ICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// ErrorPayload explains a rejected message.
type ErrorPayload struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

// OfferPayload is sent by a controller to a host to start a media session
// (ADR-003). The PIN is the interim M1 pairing secret verified by the host;
// M3 replaces it with per-device argon2id passwords.
type OfferPayload struct {
	SDP string `json:"sdp"`
	PIN string `json:"pin,omitempty"`
}

// AnswerPayload is the host's reply to a valid offer.
type AnswerPayload struct {
	SDP string `json:"sdp"`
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

// ValidateHello checks role, device id, and protocol version.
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
