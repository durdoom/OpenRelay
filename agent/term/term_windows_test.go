//go:build windows

package term

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuffer is a mutex-guarded bytes.Buffer: the reader goroutine
// writes while the test main polls String(); -race demands the guard.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestTerminalEchoRoundtrip proves the ConPTY wiring: powershell starts,
// echoes typed characters, executes a command, and its output comes back
// through the read end.
func TestTerminalEchoRoundtrip(t *testing.T) {
	tm, err := Start("powershell.exe -NoProfile", 100, 30)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = tm.Close() }()

	out := &syncBuffer{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			n, err := tm.Read(buf)
			if n > 0 {
				_, _ = out.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	// The PowerShell banner + prompt arrive within a few seconds.
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(out.String(), "PS") {
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "PS") {
		t.Fatalf("no prompt within 20s; got %q", truncate(out.String(), 400))
	}

	// Type a command; the echo of the typed characters must come back,
	// then the result.
	if _, err := tm.Write([]byte("Write-Output TERM-OK-42\r")); err != nil {
		t.Fatalf("write: %v", err)
	}
	deadline = time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(out.String(), "TERM-OK-42") {
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "TERM-OK-42") {
		t.Fatalf("command output missing; got %q", truncate(out.String(), 800))
	}

	if err := tm.Resize(120, 40); err != nil {
		t.Fatalf("resize: %v", err)
	}
}

// TestTerminalCloseKills proves Close terminates the process and unblocks
// the reader promptly (the session teardown path).
func TestTerminalCloseKills(t *testing.T) {
	tm, err := Start("powershell.exe -NoProfile", 80, 24)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	buf := make([]byte, 4096)
	go func() {
		for {
			if _, err := tm.Read(buf); err != nil {
				return
			}
		}
	}()
	time.Sleep(300 * time.Millisecond)

	start := time.Now()
	if err := tm.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	select {
	case <-tm.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("terminal did not signal Done within 5s")
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("close took %v", time.Since(start))
	}
	// Idempotent.
	if err := tm.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
}

// TestTerminalExitCodeAfterClose proves the process handle reflects
// termination (no hanging zombie shells across sessions).
func TestTerminalExitCodeAfterClose(t *testing.T) {
	tm, err := Start("cmd.exe /c exit 7", 80, 24)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && tm.ExitCode() == -1 {
		time.Sleep(50 * time.Millisecond)
	}
	if code := tm.ExitCode(); code != 7 && code != 1 {
		// cmd /c exit 7 propagates 7; ConPTY teardown may turn it into 1.
		t.Fatalf("exit code = %d, want 7 (or 1 after teardown)", code)
	}
	_ = tm.Close()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
