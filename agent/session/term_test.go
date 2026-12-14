package session_test

import (
	"encoding/json"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"openrelay/agent/input"
	"openrelay/agent/session"
	"openrelay/internal/signaling"
)

// collectTerm streams binary or-term frames into a buffer for the whole
// duration, then returns everything received as a string. The typed
// command goes in parallel via dc.Send (PTY stdin). The mutex guards
// the builder: pion fires OnMessage on its own goroutine, so both the
// writes and the final read are serialized.
func collectTerm(dc *webrtc.DataChannel, dur time.Duration) string {
	var mu sync.Mutex
	var sb strings.Builder
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		if msg.IsString {
			return
		}
		mu.Lock()
		sb.Write(msg.Data)
		mu.Unlock()
	})
	time.Sleep(dur)
	mu.Lock()
	defer mu.Unlock()
	return sb.String()
}

// TestSessionTerminalRoundtrip proves the or-term channel end to end:
// the host starts a shell on channel open, echoed input and command
// output stream back as binary frames, and resize is accepted silently.
func TestSessionTerminalRoundtrip(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a real shell")
	}
	if runtime.GOOS != "windows" {
		t.Skip("ConPTY terminal is Windows-only; the stub answers term-denied")
	}
	_, dcs, _ := loopback(t, sessionCfgTerm(), []string{"or-term"})
	dc := dcs["or-term"]

	// Let the banner arrive, then type the command while output collects.
	time.Sleep(1500 * time.Millisecond)
	if err := dc.Send([]byte("echo TERM-OK-42\r\n")); err != nil {
		t.Fatalf("send command: %v", err)
	}
	out := collectTerm(dc, 3*time.Second)
	if !strings.Contains(out, "TERM-OK-42") {
		t.Fatalf("no shell output with marker; got %.400q", out)
	}

	// Resize must be accepted without breaking the channel.
	resize, _ := json.Marshal(&map[string]any{"kind": "resize", "cols": 120, "rows": 40})
	if err := dc.SendText(string(resize)); err != nil {
		t.Fatalf("resize send: %v", err)
	}
	if err := dc.Send([]byte("echo MORE-OK\r\n")); err != nil {
		t.Fatalf("post-resize write: %v", err)
	}
	out = collectTerm(dc, 3*time.Second)
	if !strings.Contains(out, "MORE-OK") {
		t.Fatalf("no output after resize; got %.400q", out)
	}
}

// TestSessionTerminalDenied proves the consent gate: without input
// control the host answers term-denied and never starts a shell.
func TestSessionTerminalDenied(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a real shell path (denied before start)")
	}
	if runtime.GOOS != "windows" {
		t.Skip("exercises the Windows ConPTY start path")
	}
	cfg := sessionCfgTerm()
	cfg.Mode = signaling.ModeAssisted
	cfg.AllowInput = false
	_, dcs, _ := loopback(t, cfg, []string{"or-term"})
	dc := dcs["or-term"]

	denied := make(chan string, 1)
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		if msg.IsString {
			select {
			case denied <- string(msg.Data):
			default:
			}
		}
	})
	select {
	case msg := <-denied:
		if !strings.Contains(msg, "term-denied") || !strings.Contains(msg, "input-consent-required") {
			t.Fatalf("wrong deny payload: %s", msg)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no term-denied within 10s")
	}
}

// TestSessionTerminalDisabled proves an empty TermShell host silently
// ignores the or-term channel: no shell, no reply, session still fine.
func TestSessionTerminalDisabled(t *testing.T) {
	_, dcs, _ := loopback(t, session.Config{TermShell: ""}, []string{"or-term"})
	dc := dcs["or-term"]
	got := make(chan webrtc.DataChannelMessage, 1)
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		select {
		case got <- msg:
		default:
		}
	})
	// Nothing should ever arrive.
	if err := dc.Send([]byte("dir\r\n")); err != nil {
		t.Fatalf("send on ignored channel: %v", err)
	}
	select {
	case msg := <-got:
		t.Fatalf("unexpected message from disabled terminal: %v", msg)
	case <-time.After(1500 * time.Millisecond):
	}
}

// sessionCfgTerm is a control-grade config with a fast shell (cmd.exe
// starts in ~100ms vs seconds for powershell).
func sessionCfgTerm() session.Config {
	return session.Config{
		TermShell: "cmd.exe /q",
		Injector:  input.InjectorFunc(func(input.Event) error { return nil }),
		Mode:      signaling.ModeManaged,
	}
}

// relayTermMgr starts a relay session with the terminal mounted and
// returns the manager and the recorder. The tunnel mount happens on the
// relay answer, like production; FPS is throttled so the media stream
// never floods the recorder while the test watches the term channel.
func relayTermMgr(t *testing.T, cfg session.Config) (*session.Manager, *recorder) {
	t.Helper()
	if cfg.Source == nil {
		cfg.Source = &stubSource{}
	}
	if cfg.FPS == 0 {
		cfg.FPS = 4
	}
	mgr := session.NewManager(cfg)
	rec := newRecorder(t)
	go mgr.HandleOffer("ctrl-term", signaling.OfferPayload{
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

// collectChan drains chan-flagged frames for the whole duration, plus a
// settle window that ends on 100 ms of quiet or a 500 ms cap (a still
// running stream never goes quiet — the cap keeps this bounded).
func collectChan(rec *recorder, dur time.Duration) string {
	var mu sync.Mutex
	var sb strings.Builder
	deadline := time.After(dur)
collect:
	for {
		select {
		case frame := <-rec.chanFr:
			mu.Lock()
			sb.Write(frame[1:]) // strip the chan tag
			mu.Unlock()
		case <-deadline:
			break collect
		}
	}
	settleCap := time.After(500 * time.Millisecond)
settle:
	for {
		select {
		case frame := <-rec.chanFr:
			mu.Lock()
			sb.Write(frame[1:])
			mu.Unlock()
		case <-time.After(100 * time.Millisecond):
			break settle
		case <-settleCap:
			break settle
		}
	}
	mu.Lock()
	defer mu.Unlock()
	return sb.String()
}

// countChan counts chan-flagged frames until the deadline, plus the
// same bounded settle window.
func countChan(rec *recorder, dur time.Duration) int {
	n := 0
	deadline := time.After(dur)
count:
	for {
		select {
		case <-rec.chanFr:
			n++
		case <-deadline:
			break count
		}
	}
	settleCap := time.After(500 * time.Millisecond)
settle:
	for {
		select {
		case <-rec.chanFr:
			n++
		case <-time.After(100 * time.Millisecond):
			break settle
		case <-settleCap:
			break settle
		}
	}
	return n
}

// TestRelayTermTunnel proves the or-term protocol end to end through the
// tunnel shapes: chan-open spawns the shell, stdin rides chan binary
// frames, PTY output comes back the same way, resize works, chan-close
// kills the shell and the panel gets no more output.
func TestRelayTermTunnel(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a real shell")
	}
	if runtime.GOOS != "windows" {
		t.Skip("ConPTY terminal is Windows-only")
	}
	mgr, rec := relayTermMgr(t, sessionCfgTerm())

	// chan-open → the agent spawns cmd.
	mgr.HandleRelay("ctrl-term", signaling.RelayPayload{
		Ch:   signaling.ChanTerm,
		Text: `{"kind":"chan-open"}`,
	})
	// Type a marker command once the banner settles.
	time.Sleep(1500 * time.Millisecond)
	mgr.HandleRelayBinary("ctrl-term", append([]byte(signaling.ChanTerm), []byte("echo RELAY-TERM-42\r\n")...))
	out := collectChan(rec, 3*time.Second)
	if !strings.Contains(out, "RELAY-TERM-42") {
		t.Fatalf("no shell output through the tunnel; got %.400q", out)
	}

	// Resize rides a chan-tagged envelope and must not break anything.
	mgr.HandleRelay("ctrl-term", signaling.RelayPayload{
		Ch:   signaling.ChanTerm,
		Text: `{"kind":"resize","cols":120,"rows":40}`,
	})
	mgr.HandleRelayBinary("ctrl-term", append([]byte(signaling.ChanTerm), []byte("echo RELAY-TERM-AFTER-RESIZE\r\n")...))
	out = collectChan(rec, 3*time.Second)
	if !strings.Contains(out, "RELAY-TERM-AFTER-RESIZE") {
		t.Fatalf("no output after resize; got %.400q", out)
	}

	// chan-close kills the shell (the log gains "terminal shell exited"
	// or "terminal close failed"=no; assert silence afterwards).
	mgr.HandleRelay("ctrl-term", signaling.RelayPayload{
		Ch:   signaling.ChanTerm,
		Text: `{"kind":"chan-close"}`,
	})
	time.Sleep(300 * time.Millisecond)
	mgr.HandleRelayBinary("ctrl-term", append([]byte(signaling.ChanTerm), []byte("echo SHOULD-NOT-RUN\r\n")...))
	if out := collectChan(rec, 1200*time.Millisecond); strings.Contains(out, "SHOULD-NOT-RUN") {
		t.Fatalf("shell survived chan-close: %.200q", out)
	}
	mgr.Drop("ctrl-term")
}

// TestRelayTermDenied proves the consent gate moved into startShell: a
// tunnel chan-open without input control answers term-denied with the
// same payload shape the p2p path uses.
func TestRelayTermDenied(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("exercises the Windows ConPTY start path")
	}
	cfg := sessionCfgTerm()
	cfg.Mode = signaling.ModeAssisted
	mgr, rec := relayTermMgr(t, cfg)
	mgr.HandleRelay("ctrl-term", signaling.RelayPayload{
		Ch:   signaling.ChanTerm,
		Text: `{"kind":"chan-open"}`,
	})
	deadline := time.After(5 * time.Second)
	for {
		select {
		case rp := <-rec.relay:
			if rp.Ch == signaling.ChanTerm && strings.Contains(rp.Text, "term-denied") && strings.Contains(rp.Text, "input-consent-required") {
				mgr.Drop("ctrl-term")
				return
			}
		case <-deadline:
			t.Fatal("no term-denied through the tunnel within 5s")
		}
	}
}
