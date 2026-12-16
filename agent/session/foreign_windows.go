//go:build windows

package session

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/Microsoft/go-winio"

	"openrelay/agent/worker"
)

// Parent side of session targeting: spawn a capture helper into a
// foreign login session (through the SYSTEM service's spawn RPC) and
// pump its frames/controls into the session Manager. The helper's
// lifetime is one view session — the parent closes the pipe and the
// helper exits on EOF.
//
// Security note: both pipes grant BUILTIN\Users access with
// unguessable names (the helper pipe carries a GUID; the spawn pipe
// checks the client image lives beside the service binary). The offer
// itself is already gated by the hub's controller token, so this only
// narrows local-process access.

const (
	spawnPipeName  = `\\.\pipe\openrelay-spawn`
	spawnTimeout   = 8 * time.Second
	helperDialWait = 10 * time.Second
)

// pipeUsersSDDL grants GENERIC_ALL to SYSTEM and BUILTIN\Users on the
// helper/spawn pipes.
const pipeUsersSDDL = "D:P(A;;GA;;;SY)(A;;GA;;;BU)"

// NewHelperSpawner builds the production helper spawner (Windows):
// service spawn RPC + local pipe handshake. Never nil on Windows.
func NewHelperSpawner(log *slog.Logger) HelperSpawner {
	return &helperSpawner{log: log}
}

type helperSpawner struct {
	log *slog.Logger
}

// Ensure connects (spawning via the service when needed) to a capture
// helper inside the login session identified by wtsID and returns it
// ready (handshake done, display list known). The caller owns the
// helper: Close when the view session ends.
func (s *helperSpawner) Ensure(ctx context.Context, sessionID string, wtsID uint32) (*worker.Helper, error) {
	// The parent pipe must exist before the spawn request: the helper
	// connects to it within its first seconds.
	guid, err := newGUID()
	if err != nil {
		return nil, err
	}
	pipeName := fmt.Sprintf(`\\.\pipe\openrelay-helper-%s`, guid)
	ln, err := winio.ListenPipe(pipeName, &winio.PipeConfig{
		// SYSTEM (the spawn path checks it) plus every interactive user:
		// the helper runs as the TARGET session's user, which may differ
		// from the parent's console user. The GUID name is the gate.
		SecurityDescriptor: pipeUsersSDDL,
	})
	if err != nil {
		return nil, fmt.Errorf("listen helper pipe: %w", err)
	}
	defer func() { _ = ln.Close() }()

	if err := s.spawn(ctx, sessionID, wtsID, pipeName); err != nil {
		return nil, err
	}

	acceptCtx, cancel := context.WithTimeout(ctx, helperDialWait)
	defer cancel()
	type accepted struct {
		c   net.Conn
		err error
	}
	ch := make(chan accepted, 1)
	go func() {
		c, err := ln.Accept()
		ch <- accepted{c, err}
	}()
	var c net.Conn
	select {
	case a := <-ch:
		if a.err != nil {
			return nil, fmt.Errorf("accept helper: %w", a.err)
		}
		c = a.c
	case <-acceptCtx.Done():
		return nil, fmt.Errorf("helper did not connect within %s", helperDialWait)
	}
	// Exactly one helper per pipe: any second connection (a spurious
	// client probing the name) is closed immediately.
	go func() {
		if extra, err := ln.Accept(); err == nil {
			_ = extra.Close()
		}
	}()

	h := worker.NewHelper(c, s.log)
	if err := h.Handshake(acceptCtx); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("helper handshake: %w", err)
	}
	s.log.Info("capture helper ready", "session", sessionID, "wts", wtsID,
		"displays", len(h.Displays()))
	return h, nil
}

// spawn asks the SYSTEM service to place a helper in the target
// session, wired back to pipeName.
func (s *helperSpawner) spawn(ctx context.Context, sessionID string, wtsID uint32, pipeName string) error {
	_ = ctx // the deadlines below bound the RPC
	t := spawnTimeout
	c, err := winio.DialPipe(spawnPipeName, &t)
	if err != nil {
		return fmt.Errorf("spawn service unreachable: %w", err)
	}
	defer func() { _ = c.Close() }()

	req, _ := json.Marshal(&spawnRequest{
		Op:      "spawn",
		Session: wtsID,
		Parent:  pipeName,
	})
	_ = c.SetWriteDeadline(time.Now().Add(spawnTimeout))
	if _, err := c.Write(req); err != nil {
		return fmt.Errorf("spawn request: %w", err)
	}
	_ = c.SetReadDeadline(time.Now().Add(spawnTimeout))
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("spawn reply: %w", err)
	}
	var reply spawnReply
	if err := json.Unmarshal(line, &reply); err != nil {
		return fmt.Errorf("spawn reply decode: %w", err)
	}
	if !reply.OK {
		// Map the service's verdict to a controller-visible denial: an
		// unknown/gone session says so; anything else stays generic.
		if strings.Contains(reply.Err, "not viewable") {
			return foreignDeniedErr{reason: "no-session"}
		}
		return fmt.Errorf("spawn denied: %s", reply.Err)
	}
	s.log.Info("helper spawned", "session", sessionID, "wts", wtsID, "pid", reply.PID)
	return nil
}

// spawnRequest/spawnReply are the service spawn RPC wire types (the
// server lives in cmd/agent; newline-delimited JSON, one pipe
// connection per request).
type spawnRequest struct {
	Op      string `json:"op"`
	Session uint32 `json:"session"`
	Parent  string `json:"parent"`
}

type spawnReply struct {
	OK  bool   `json:"ok"`
	PID uint32 `json:"pid"`
	Err string `json:"err,omitempty"`
}

// newGUID renders a fresh random GUID (dashed hex) for pipe names.
func newGUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
