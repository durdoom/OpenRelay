package session_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"openrelay/agent/audio"
	"openrelay/agent/session"
	"openrelay/internal/signaling"
)

// stubAudioSrc yields one fresh full frame roughly every 20 ms (real
// audio pace) — an unpaced stub floods the tunnel at CPU speed and no
// drain loop can ever see the channel go quiet.
type stubAudioSrc struct {
	next time.Time
	n    int
}

func (s *stubAudioSrc) ReadPacket() ([]byte, error) {
	if time.Now().Before(s.next) {
		return nil, nil // engine buffer empty (caller sleeps 8 ms)
	}
	s.next = time.Now().Add(20 * time.Millisecond)
	s.n++
	return bytes.Repeat([]byte{byte(s.n)}, audio.FrameBytes), nil
}

func (s *stubAudioSrc) Stop() {}

// relayAudioMgr starts a relay session with the audio stub mounted.
// FPS is throttled so the media stream never floods the recorder while
// the test watches the audio channel.
func relayAudioMgr(t *testing.T, prov audio.Provider) (*session.Manager, *recorder) {
	t.Helper()
	mgr := session.NewManager(session.Config{
		Source: &stubSource{},
		FPS:    4,
		Mode:   signaling.ModeManaged,
		Audio:  prov,
	})
	rec := newRecorder(t)
	go mgr.HandleOffer("ctrl-audio", signaling.OfferPayload{
		Transport: signaling.TransportRelay,
	}, session.Sender{Reply: rec.reply, ReplyBinary: rec.replyBinary, ReplyChan: rec.replyChan})
	select {
	case a := <-rec.answers:
		if a.Transport != signaling.TransportRelay {
			t.Fatalf("transport %q, want relay", a.Transport)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no relay answer")
	}
	return mgr, rec
}

// TestRelayAudioTunnel proves the one-way audio stream over the tunnel:
// chan-open starts the capture, frames flow as chan binary frames, and
// chan-close stops the capture (frames stop arriving).
func TestRelayAudioTunnel(t *testing.T) {
	mgr, rec := relayAudioMgr(t, func() (audio.Source, error) { return &stubAudioSrc{}, nil })

	mgr.HandleRelay("ctrl-audio", signaling.RelayPayload{
		Ch:   signaling.ChanAudio,
		Text: `{"kind":"chan-open"}`,
	})
	n := countChan(rec, 700*time.Millisecond)
	if n < 3 {
		t.Fatalf("audio frames through the tunnel = %d, want a stream", n)
	}

	// chan-close must stop the capture: nearly no frames afterwards
	// (one in-flight frame is tolerable).
	mgr.HandleRelay("ctrl-audio", signaling.RelayPayload{
		Ch:   signaling.ChanAudio,
		Text: `{"kind":"chan-close"}`,
	})
	after := countChan(rec, 700*time.Millisecond)
	if after > 2 {
		t.Fatalf("capture survived chan-close: %d frames after close", after)
	}
	mgr.Drop("ctrl-audio")
}

// TestRelayAudioUnsupported proves an audio-less host answers the
// tunnel chan-open with an explicit denial instead of silence.
func TestRelayAudioUnsupported(t *testing.T) {
	mgr, rec := relayAudioMgr(t, nil)
	mgr.HandleRelay("ctrl-audio", signaling.RelayPayload{
		Ch:   signaling.ChanAudio,
		Text: `{"kind":"chan-open"}`,
	})
	deadline := time.After(5 * time.Second)
	for {
		select {
		case rp := <-rec.relay:
			if rp.Ch == signaling.ChanAudio && strings.Contains(rp.Text, "audio-denied") && strings.Contains(rp.Text, "audio-unsupported") {
				mgr.Drop("ctrl-audio")
				return
			}
		case <-deadline:
			t.Fatal("no audio-denied through the tunnel within 5s")
		}
	}
}
