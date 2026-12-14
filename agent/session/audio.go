package session

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"

	"openrelay/agent/audio"
	"openrelay/internal/signaling"
)

// audioState is the per-session or-audio channel handler (ADR-009 M4c):
// one-way host→controller stream of 48 kHz mono s16le frames captured
// from the default render endpoint (WASAPI loopback). Session-grade
// consent: the view session authorizes it, and the host logs a loud
// notice when capture starts. Backpressure drops frames whole once the
// channel queues past the limit — audio is real-time, never delayed.
// On the relay tunnel (amendment 3) capture starts on the chan-open
// control instead of channel open; frames go through the chanSink.
type audioState struct {
	m     *Manager
	act   *activeSession
	sink  chanSink
	relay bool

	cap    audio.Source
	mu     sync.Mutex
	pump   bool // pump goroutine running
	bad    atomic.Int64
	frames atomic.Int64
}

// serveAudio wires the or-audio channel. Capture starts on channel open
// (p2p) or the chan-open control (tunnel) and dies with the channel; a
// controller that never opens the channel never touches the capture
// machinery at all.
func (m *Manager) serveAudio(act *activeSession, dc *webrtc.DataChannel) {
	var st *audioState
	if dc != nil {
		st = &audioState{m: m, act: act, sink: dcSinkChan{dc}}
		dc.OnOpen(func() { st.startCapture() })
		dc.OnMessage(func(msg webrtc.DataChannelMessage) {
			// One-way channel: inbound frames are protocol violations.
			st.bad.Add(1)
		})
		dc.OnClose(func() { st.cleanup() })
	} else {
		st = &audioState{
			m: m, act: act,
			sink:  relaySinkChan{snd: act.relay, tag: signaling.ChanAudio, bytes: &act.relayBytes},
			relay: true,
		}
	}
	act.audioSt.Store(st)
}

// tunnel routes one relay-tunnel message: only the lifecycle controls
// are expected inbound — the channel is one-way.
func (st *audioState) tunnel(data []byte) {
	var c struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(data, &c); err != nil {
		st.bad.Add(1)
		return
	}
	switch c.Kind {
	case "chan-open":
		st.startCapture()
	case "chan-close":
		st.cleanup()
	default:
		st.bad.Add(1)
	}
}

// startCapture opens the loopback capture — the p2p OnOpen body, and
// the tunnel's chan-open action.
func (st *audioState) startCapture() {
	if st.m.cfg.Audio == nil {
		st.sendDenied("audio-unsupported")
		return
	}
	cap, err := st.m.cfg.Audio() // one loopback capture per channel
	if err != nil {
		st.m.log.Warn("audio capture unavailable", "from", st.act.peerID, "err", err)
		st.sendDenied("audio-unavailable")
		return
	}
	st.cap = cap
	st.mu.Lock()
	st.pump = true
	st.mu.Unlock()
	st.act.audios.Add(1)
	st.m.log.Warn("AUDIO CAPTURE STARTED: controller hears this host's playback",
		"from", st.act.peerID, "tunnel", st.relay)
	go st.pumpLoop()
}

// sendDenied delivers the unsupported/unavailable notice.
func (st *audioState) sendDenied(reason string) {
	b, err := json.Marshal(&map[string]string{"kind": "audio-denied", "reason": reason})
	if err != nil {
		return
	}
	_ = st.sink.SendText(string(b))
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
			if st.sink.BufferedAmount() > 2*1024*1024 {
				dropped++
				continue
			}
			if st.sink.Send(frame) != nil {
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

// cleanup stops capture and the pump when the channel dies (dc.OnClose
// on p2p, chan-close or capture end on the tunnel). Idempotent.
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
