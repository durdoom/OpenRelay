//go:build windows

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"sync"
	"time"

	"openrelay/internal/signaling"
)

// Helper is the parent-side handle to one capture helper (foreign
// session). It owns the pipe: the handshake, frame pump and control
// writes. One active stream at a time; Close ends the helper process
// (EOF).
type Helper struct {
	conn net.Conn
	log  *slog.Logger

	wr  *bufio.Writer
	wmu chan struct{} // pipe-write mutex

	displays []signaling.DisplayInfo
	virt     *virtRect

	closeOnce sync.Once
}

// NewHelper wraps an accepted pipe connection.
func NewHelper(c net.Conn, log *slog.Logger) *Helper {
	return &Helper{
		conn: c,
		log:  log,
		wr:   bufio.NewWriterSize(c, 512*1024),
		wmu:  make(chan struct{}, 1),
	}
}

// Handshake waits for the helper's ready message (displays + virtual
// bounds), bounded by ctx.
func (h *Helper) Handshake(ctx context.Context) error {
	type result struct {
		payload []byte
		err     error
	}
	ch := make(chan result, 1)
	go func() {
		typ, payload, err := ReadMsg(bufio.NewReader(h.conn))
		ch <- result{func() []byte {
			if typ == typeJSON {
				return payload
			}
			return nil
		}(), err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		var ready ReadyMsg
		if err := json.Unmarshal(r.payload, &ready); err != nil {
			return err
		}
		h.displays = ready.Displays
		if ready.Virt != nil {
			h.virt = ready.Virt
		}
		return nil
	case <-ctx.Done():
		_ = h.conn.Close() // unblocks the pending read
		return ctx.Err()
	}
}

// Displays returns the helper session's display list (handshake data).
func (h *Helper) Displays() []signaling.DisplayInfo { return h.displays }

// VirtBounds reports the helper session's virtual-desktop bounds and
// whether they are known (input remap input; false = no remap).
func (h *Helper) VirtBounds() (x, y, w, hgt int, ok bool) {
	if h.virt == nil {
		return 0, 0, 0, 0, false
	}
	return h.virt.X, h.virt.Y, h.virt.W, h.virt.H, true
}

// Start begins streaming the display with the stream parameters.
func (h *Helper) Start(m StartMsg) error { return h.write(&m) }

// StopSync ends the stream and waits for the stopped echo (best-effort;
// a missed echo just costs the helper a clean exit message).
func (h *Helper) StopSync() {
	_ = h.write(&simpleMsg{Type: MsgStop})
}

// Keyframe asks the helper's encoder for a full next frame.
func (h *Helper) Keyframe() { _ = h.write(&simpleMsg{Type: MsgKeyframe}) }

// Wake pokes the helper's capture loop (input just landed).
func (h *Helper) Wake() { _ = h.write(&simpleMsg{Type: MsgWake}) }

// Policy adjusts quality (nil = keep) and tile support (nil = keep).
func (h *Helper) Policy(quality *int, tiles *bool) {
	_ = h.write(&PolicyMsg{Quality: quality, Tiles: tiles})
}

// InputRaw forwards one consent-gated controller event (raw JSON).
func (h *Helper) InputRaw(raw []byte) error {
	return h.write(&InputMsg{Raw: string(raw)})
}

// Switch moves the stream to another display.
func (h *Helper) Switch(display int) error {
	return h.write(&SwitchMsg{Display: display})
}

// write sends one control message (serialized, 5 s write deadline).
func (h *Helper) write(v any) error {
	h.wmu <- struct{}{}
	defer func() { <-h.wmu }()
	_ = h.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return WriteMsg(h.wr, v)
}

// ctrlMsg is one pumped control message from the helper.
type ctrlMsg = simpleMsg

// Pump reads helper messages until the pipe dies: frames go to onFrame,
// control echoes to onCtrl (display/display-fail/stopped/input-fail).
// It returns nil on clean EOF, the error otherwise.
func (h *Helper) Pump(onFrame func(jpeg []byte, hdr FrameHeader), onCtrl func(ctrlMsg)) error {
	r := bufio.NewReaderSize(h.conn, 64*1024)
	for {
		typ, payload, err := ReadMsg(r)
		if err != nil {
			return err
		}
		switch typ {
		case typeFrame:
			hb, jpeg, err := DecodeFrame(payload)
			if err != nil {
				continue
			}
			var hdr FrameHeader
			_ = json.Unmarshal(hb, &hdr)
			onFrame(jpeg, hdr)
		case typeJSON:
			var m simpleMsg
			if err := json.Unmarshal(payload, &m); err != nil {
				continue
			}
			onCtrl(m)
		}
	}
}

// Close ends the helper: the pipe closes, the helper sees EOF and
// exits. Safe to call multiple times.
func (h *Helper) Close() {
	h.closeOnce.Do(func() { _ = h.conn.Close() })
}
