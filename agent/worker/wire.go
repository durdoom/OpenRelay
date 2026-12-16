// Package worker implements the capture-helper protocol for session
// targeting (roadmap): a helper agent process spawned INTO a foreign
// login session streams encoded frames up a local named pipe and takes
// stream policy + input down it, while the parent agent child — which
// owns signaling, WebRTC and the session Manager — stays a dumb
// transport. One helper serves one active stream at a time; its
// lifetime is one view session (the parent closes the pipe, the helper
// exits on EOF).
//
// Framing: every message is [u32 LE total][u8 type][payload] with
// total = 1 + len(payload). Type json carries one control message;
// type frame carries one encoded JPEG with its header.
package worker

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"openrelay/internal/signaling"
)

// maxFrameBytes bounds one encoded frame (the pipe is local; real
// frames at max quality are well under this — the cap only stops a
// broken peer from exhausting memory).
const maxFrameBytes = 16 << 20 // 16 MiB

// maxJSONBytes bounds one control message.
const maxJSONBytes = 1 << 20 // 1 MiB

// Message types.
const (
	typeJSON  byte = 1
	typeFrame byte = 2
)

// ErrClosed marks an intentional pipe close (parent or helper side).
var ErrClosed = errors.New("worker pipe closed")

// StartMsg tells the helper to begin streaming a display.
type StartMsg struct {
	Type     string `json:"type"` // "start"
	Display  int    `json:"display"`
	FPS      int    `json:"fps"`
	Quality  int    `json:"quality"`
	MaxWidth int    `json:"max_width,omitempty"`
	Tiles    bool   `json:"tiles"`
}

// PolicyMsg adjusts the running stream: quality ladder target and
// tile-delta support announced by the controller.
type PolicyMsg struct {
	Type    string `json:"type"` // "policy"
	Quality *int   `json:"quality,omitempty"`
	Tiles   *bool  `json:"tiles,omitempty"`
}

// SwitchMsg moves a running stream to another display.
type SwitchMsg struct {
	Type    string `json:"type"` // "switch"
	Display int    `json:"display"`
}

// InputMsg forwards one raw controller input event (the original JSON
// the parent parsed and consent-gated): the helper re-parses, remaps
// mouse coordinates with its own session geometry and injects.
type InputMsg struct {
	Type string `json:"type"` // "input"
	Raw  string `json:"raw"`
}

// ReadyMsg is the helper's handshake: its session's display list and
// virtual-desktop bounds (the parent needs both to remap answers and
// validate offers without a second round-trip).
type ReadyMsg struct {
	Type     string                  `json:"type"` // "ready"
	Displays []signaling.DisplayInfo `json:"displays"`
	Virt     *virtRect               `json:"virt,omitempty"`
}

// virtRect is the helper session's virtual-desktop bounds for input
// remapping (nil = no remap: single-display or headless).
type virtRect struct {
	X, Y, W, H int
}

// Simple control messages, keyed by type alone.
const (
	MsgStop        = "stop"         // parent → helper: end the stream
	MsgKeyframe    = "keyframe"     // parent → helper: next frame full
	MsgWake        = "wake"         // parent → helper: capture now
	MsgStopped     = "stopped"      // helper → parent: stream ended
	MsgDisplayEcho = "display"      // helper → parent: switched, new index
	MsgDisplayFail = "display-fail" // helper → parent: switch denied
	MsgInputFailed = "input-fail"   // helper → parent: injection failed
)

// CtrlMsg is one keyed control message from the helper (display echo,
// stream end, input failure).
type CtrlMsg = simpleMsg

// simpleMsg is the envelope for keyed control messages.
type simpleMsg struct {
	Type    string `json:"type"`
	Display int    `json:"display,omitempty"` // display/display-fail echoes
	Err     string `json:"err,omitempty"`     // input-fail reason
}

// WriteMsg writes one JSON control message.
func WriteMsg(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeMsg(w, typeJSON, b)
}

// WriteFrame writes one frame message: header JSON + JPEG in payload.
func WriteFrame(w io.Writer, header []byte, jpeg []byte) error {
	payload := make([]byte, 4, 4+len(header)+len(jpeg))
	binary.LittleEndian.PutUint32(payload, uint32(len(header)))
	payload = append(payload, header...)
	payload = append(payload, jpeg...)
	return writeMsg(w, typeFrame, payload)
}

// ReadMsg reads one message: returns the type and payload. JSON
// payloads are the raw bytes (unmarshal by the caller against the
// message kind it expects); frame payloads decode via DecodeFrame.
func ReadMsg(r io.Reader) (typ byte, payload []byte, err error) {
	var total uint32
	if err := binary.Read(r, binary.LittleEndian, &total); err != nil {
		return 0, nil, err
	}
	if total < 1 || total > maxFrameBytes+maxJSONBytes+5 {
		return 0, nil, fmt.Errorf("message size %d out of range", total)
	}
	buf := make([]byte, total)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	typ, payload = buf[0], buf[1:]
	switch typ {
	case typeJSON:
		if len(payload) > maxJSONBytes {
			return 0, nil, errors.New("control message too large")
		}
	case typeFrame:
		if len(payload) < 4 {
			return 0, nil, errors.New("frame message truncated")
		}
		hl := binary.LittleEndian.Uint32(payload)
		if int(hl) > len(payload)-4 {
			return 0, nil, errors.New("frame header out of range")
		}
	default:
		return 0, nil, fmt.Errorf("unknown message type %d", typ)
	}
	return typ, payload, nil
}

// DecodeFrame splits a frame payload into its header (JSON) and JPEG
// bytes; the caller unmarshals the header into FrameHeader.
func DecodeFrame(payload []byte) (header []byte, jpeg []byte, err error) {
	if len(payload) < 4 {
		return nil, nil, errors.New("frame payload truncated")
	}
	hl := int(binary.LittleEndian.Uint32(payload))
	if hl > len(payload)-4 {
		return nil, nil, errors.New("frame header out of range")
	}
	return payload[4 : 4+hl], payload[4+hl:], nil
}

// FrameHeader is the per-frame metadata line (DecodeFrame's JSON).
type FrameHeader struct {
	CapMs    int     `json:"cap"`
	EncMs    int     `json:"enc"`
	CX       float64 `json:"cx,omitempty"`
	CY       float64 `json:"cy,omitempty"`
	CursorOK bool    `json:"cok"`
}

// writeMsg writes one framed message. The length prefix covers the
// type byte plus the payload.
func writeMsg(w io.Writer, typ byte, payload []byte) error {
	head := [4]byte{}
	binary.LittleEndian.PutUint32(head[:], uint32(1+len(payload)))
	if _, err := w.Write(head[:]); err != nil {
		return err
	}
	if _, err := w.Write([]byte{typ}); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}
