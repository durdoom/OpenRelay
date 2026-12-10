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
