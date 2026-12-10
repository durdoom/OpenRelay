package session

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"

	"openrelay/agent/term"
)

// termState is the per-session or-term channel handler (ADR-009 M4b).
// Binary frames are PTY bytes in both directions; the only text frame is
// the controller's resize request inbound and the host's term-denied
// notice outbound. The shell process lives exactly as long as the
// channel: OnClose kills it, and a natural shell exit closes the channel.
type termState struct {
	m   *Manager
	act *activeSession
	dc  *webrtc.DataChannel

	mu  sync.Mutex
	tm  *term.Terminal
	// pending holds stdin bytes that arrived while the shell was still
	// starting (the controller may type the moment the channel opens);
	// flushed into the PTY once Start returns. Capped defensively.
	pending [][]byte
	bad     atomic.Int64
}

// termCtl is the one inbound control envelope: {"kind":"resize",...}.
type termCtl struct {
	Kind string `json:"kind"`
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

// sendTermDenied delivers the consent/start failure notice. pion rejects
// SendText before the channel opens, so callers run this from OnOpen.
func sendTermDenied(dc *webrtc.DataChannel, reason string) {
	b, err := json.Marshal(&map[string]string{"kind": "term-denied", "reason": reason})
	if err != nil {
		return
	}
	_ = dc.SendText(string(b))
}

// serveTerm wires the or-term channel handlers. The shell starts on
// channel open and dies with the channel (OnClose or shell exit).
func (m *Manager) serveTerm(act *activeSession, dc *webrtc.DataChannel) {
	st := &termState{m: m, act: act, dc: dc}
	dc.OnOpen(func() {
		tm, err := term.Start(m.cfg.TermShell, 80, 24)
		if err != nil {
			m.log.Warn("terminal start failed", "from", act.peerID, "err", err)
			sendTermDenied(dc, "term-start-failed")
			return
		}
		st.mu.Lock()
		st.tm = tm
		buf := st.pending
		st.pending = nil
		st.mu.Unlock()
		// Replay keystrokes typed while the shell was spawning.
		for _, b := range buf {
			if _, err := tm.Write(b); err != nil {
				break
			}
		}
		act.terms.Add(1)
		m.log.Warn("TERMINAL SESSION STARTED: controller has a shell on this host",
			"from", act.peerID, "shell", m.cfg.TermShell)
		go st.pump()
		go st.watch()
	})
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		if msg.IsString {
			st.onControl(msg.Data)
			return
		}
		st.write(msg.Data)
	})
	dc.OnClose(func() { st.cleanup() })
}

// pump streams PTY output to the controller until the shell exits or the
// channel dies.
func (st *termState) pump() {
	st.mu.Lock()
	tm := st.tm
	st.mu.Unlock()
	if tm == nil {
		return
	}
	buf := make([]byte, 16*1024)
	for {
		n, err := tm.Read(buf)
		if n > 0 {
			// Backpressure: hold output while the channel is congested.
			for st.dc.BufferedAmount() > 2*1024*1024 {
				select {
				case <-tm.Done():
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
			if st.dc.Send(buf[:n]) != nil {
				return
			}
		}
		if err != nil {
			return // EOF: shell exited or terminal closed
		}
	}
}

// watch closes the channel when the shell exits on its own, which fires
// OnClose → cleanup and shows the controller the end of the session.
func (st *termState) watch() {
	st.mu.Lock()
	tm := st.tm
	st.mu.Unlock()
	if tm == nil {
		return
	}
	<-tm.Done()
	st.m.log.Info("terminal shell exited", "from", st.act.peerID, "code", tm.ExitCode())
	_ = st.dc.Close()
}

// onControl handles the resize envelope.
func (st *termState) onControl(data []byte) {
	var c termCtl
	if err := json.Unmarshal(data, &c); err != nil || c.Kind != "resize" {
		st.bad.Add(1)
		return
	}
	st.mu.Lock()
	tm := st.tm
	st.mu.Unlock()
	if tm == nil {
		return
	}
	if err := tm.Resize(c.Cols, c.Rows); err != nil {
		st.m.log.Debug("terminal resize failed", "from", st.act.peerID, "err", err)
	}
}

// write feeds one binary frame to the shell's stdin, or holds it while
// the shell is still starting.
func (st *termState) write(data []byte) {
	st.mu.Lock()
	tm := st.tm
	if tm == nil {
		if len(st.pending) < 64*1024 {
			b := make([]byte, len(data))
			copy(b, data)
			st.pending = append(st.pending, b)
		}
		st.mu.Unlock()
		return
	}
	st.mu.Unlock()
	if _, err := tm.Write(data); err != nil {
		st.m.log.Debug("terminal write failed", "from", st.act.peerID, "err", err)
	}
}

// cleanup kills the shell when the channel dies (also fired by pc.Close
// during session teardown). Idempotent: Terminal.Close is guarded.
func (st *termState) cleanup() {
	st.mu.Lock()
	tm := st.tm
	st.tm = nil
	st.pending = nil
	st.mu.Unlock()
	if tm == nil {
		return
	}
	if err := tm.Close(); err != nil {
		st.m.log.Debug("terminal close failed", "from", st.act.peerID, "err", err)
	}
}
