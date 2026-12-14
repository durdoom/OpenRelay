package session

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"

	"openrelay/agent/term"
	"openrelay/internal/signaling"
)

// termState is the per-session or-term channel handler (ADR-009 M4b).
// Binary frames are PTY bytes in both directions; text frames are the
// controller's resize request inbound and the host's term-denied /
// term-closed notices outbound. The shell process lives exactly as long
// as the channel: OnClose kills it (p2p), chan-close kills it (tunnel),
// and a natural shell exit closes the channel (or ships term-closed on
// the tunnel). Outbound traffic goes through a chanSink: the DataChannel
// on p2p, the relay tunnel on relay sessions (ADR-010 amendment 3).
type termState struct {
	m     *Manager
	act   *activeSession
	sink  chanSink
	relay bool // relay tunnel: lifecycle rides chan-open / chan-close

	mu sync.Mutex
	tm *term.Terminal
	// pending holds stdin bytes that arrived while the shell was still
	// starting (the controller may type the moment the channel opens);
	// flushed into the PTY once Start returns. Capped defensively.
	pending [][]byte
	bad     atomic.Int64
}

// termCtl is the inbound control envelopes: {"kind":"resize"} always,
// plus {"kind":"chan-open"} / {"kind":"chan-close"} on the tunnel
// (amendment 3 — the virtual channel's open/close markers).
type termCtl struct {
	Kind string `json:"kind"`
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

// sendDenied delivers a text notice (term-denied shape, reused for
// audio).
func (st *termState) sendDenied(reason string) {
	b, err := json.Marshal(&map[string]string{"kind": "term-denied", "reason": reason})
	if err != nil {
		return
	}
	_ = st.sink.SendText(string(b))
}

// startShell spawns the PTY — the p2p OnOpen body, and the tunnel's
// chan-open action.
func (st *termState) startShell() {
	if !st.act.inputOK {
		st.m.log.Warn("terminal denied (input control disabled)", "from", st.act.peerID)
		st.sendDenied("input-consent-required")
		return
	}
	tm, err := term.Start(st.m.cfg.TermShell, 80, 24)
	if err != nil {
		st.m.log.Warn("terminal start failed", "from", st.act.peerID, "err", err)
		st.sendDenied("term-start-failed")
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
	st.act.terms.Add(1)
	st.m.log.Warn("TERMINAL SESSION STARTED: controller has a shell on this host",
		"from", st.act.peerID, "shell", st.m.cfg.TermShell, "tunnel", st.relay)
	go st.pump()
	go st.watch()
}

// serveTerm wires the or-term channel handlers. The shell starts on
// channel open (p2p) or on the chan-open control (tunnel) and dies with
// the channel (OnClose / chan-close / shell exit).
func (m *Manager) serveTerm(act *activeSession, dc *webrtc.DataChannel) {
	var st *termState
	if dc != nil {
		st = &termState{m: m, act: act, sink: dcSinkChan{dc}}
		dc.OnOpen(func() { st.startShell() })
		dc.OnMessage(func(msg webrtc.DataChannelMessage) {
			if msg.IsString {
				st.onControl(msg.Data)
				return
			}
			st.write(msg.Data)
		})
		dc.OnClose(func() { st.cleanup() })
	} else {
		st = &termState{
			m: m, act: act,
			sink:  relaySinkChan{snd: act.relay, tag: signaling.ChanTerm, bytes: &act.relayBytes},
			relay: true,
		}
	}
	act.termSt.Store(st)
}

// tunnel feeds one relay-tunnel message: chan binary frames are PTY
// stdin, the chan-tagged envelope carries the control JSON.
func (st *termState) tunnel(data []byte) {
	if len(data) > 0 && data[0] == '{' {
		var c termCtl
		if err := json.Unmarshal(data, &c); err != nil {
			st.bad.Add(1)
			return
		}
		switch c.Kind {
		case "chan-open":
			st.startShell()
		case "chan-close":
			st.cleanup()
		case "resize":
			st.onControl(data)
		default:
			st.bad.Add(1)
		}
		return
	}
	st.write(data)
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
			for st.sink.BufferedAmount() > 2*1024*1024 {
				select {
				case <-tm.Done():
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
			if st.sink.Send(buf[:n]) != nil {
				return
			}
		}
		if err != nil {
			return // EOF: shell exited or terminal closed
		}
	}
}

// watch reports the shell's natural exit: on p2p closing the DataChannel
// fires OnClose → cleanup; on the tunnel the controller gets an explicit
// term-closed notice (there is no close frame to send).
func (st *termState) watch() {
	st.mu.Lock()
	tm := st.tm
	st.mu.Unlock()
	if tm == nil {
		return
	}
	<-tm.Done()
	st.m.log.Info("terminal shell exited", "from", st.act.peerID, "code", tm.ExitCode())
	if st.relay {
		b, err := json.Marshal(&map[string]string{"kind": "term-closed"})
		if err == nil {
			_ = st.sink.SendText(string(b))
		}
		st.cleanup()
		return
	}
	_ = st.sink.Close()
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

// cleanup kills the shell when the channel dies (dc.OnClose on p2p,
// chan-close or shell exit on the tunnel). Idempotent: Terminal.Close is
// guarded.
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
