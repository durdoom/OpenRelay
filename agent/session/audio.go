package session

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"

	"openrelay/agent/audio"
)

// audioState is the per-session or-audio channel handler (ADR-009 M4c):
// one-way host→controller stream of 48 kHz mono s16le frames captured
// from the default render endpoint (WASAPI loopback). Session-grade
// consent: the view-session password authorizes it, and the host logs a
// loud notice when capture starts. Backpressure drops frames whole once
// the channel queues past the limit — audio is real-time, never delayed.
type audioState struct {
	m   *Manager
	act *activeSession
	dc  *webrtc.DataChannel

	cap    audio.Source
	mu     sync.Mutex
	pump   bool // pump goroutine running
	bad    atomic.Int64
	frames atomic.Int64
}

// serveAudio wires the or-audio channel. Capture starts on channel open
// and dies with the channel; a controller that never opens the channel
// never touches the microphone-adjacent machinery at all.
func (m *Manager) serveAudio(act *activeSession, dc *webrtc.DataChannel) {
	st := &audioState{m: m, act: act, dc: dc}
	dc.OnOpen(func() {
		if m.cfg.Audio == nil {
			sendTermDenied(dc, "audio-unsupported") // reuse the notice shape
			return
		}
		cap, err := m.cfg.Audio() // one loopback capture per channel
		if err != nil {
			m.log.Warn("audio capture unavailable", "from", act.peerID, "err", err)
			sendTermDenied(dc, "audio-unavailable")
			return
		}
		st.cap = cap
		st.mu.Lock()
		st.pump = true
		st.mu.Unlock()
		act.audios.Add(1)
		m.log.Warn("AUDIO CAPTURE STARTED: controller hears this host's playback",
			"from", act.peerID)
		go st.pumpLoop()
	})
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		// One-way channel: inbound frames are protocol violations.
		st.bad.Add(1)
	})
	dc.OnClose(func() { st.cleanup() })
}

// pumpLoop converts captured packets into wire frames and streams them,
// dropping whole frames while the channel is congested (ADR-009: audio
// prefers freshness over completeness).
func (st *audioState) pumpLoop() {
	st.mu.Lock()
	cap := st.cap
	st.mu.Unlock()
	if cap == nil {
		return
	}
	defer st.cleanup()
	dropped := 0
	for {
		st.mu.Lock()
		pumping := st.pump
		st.mu.Unlock()
		if !pumping {
			return
		}
		pkt, err := cap.ReadPacket()
		if err != nil {
			st.m.log.Debug("audio capture ended", "from", st.act.peerID, "err", err)
			return
		}
		if pkt == nil {
			time.Sleep(8 * time.Millisecond) // engine buffer empty
			continue
		}
		for _, frame := range audio.SplitFrames(pkt) {
			// Backpressure: past the limit, drop the frame (not delay it).
			if st.dc.BufferedAmount() > 2*1024*1024 {
				dropped++
				continue
			}
			if st.dc.Send(frame) != nil {
				return
			}
			st.frames.Add(1)
		}
		if dropped > 0 && dropped%250 == 0 {
			st.m.log.Warn("audio frames dropped (channel congestion)",
				"from", st.act.peerID, "dropped_total", dropped)
		}
	}
}

// cleanup stops capture and the pump when the channel dies (also fired
// by pc.Close during session teardown). Idempotent.
func (st *audioState) cleanup() {
	st.mu.Lock()
	st.pump = false
	cap := st.cap
	st.cap = nil
	st.mu.Unlock()
	if cap != nil {
		cap.Stop()
	}
}
