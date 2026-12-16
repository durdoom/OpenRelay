//go:build windows

// Spawn service (session targeting): the console-session agent asks
// the SYSTEM service to place a capture helper inside a foreign login
// session. The service listens on a fixed-name pipe; every connection
// carries one newline-JSON request and one reply. The caller is
// verified — its PID (from the pipe) must resolve to our own
// executable image, so nothing but the host agent can trigger spawns.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// spawnPipeName is the fixed-name RPC pipe the child agent dials; the
// helper pipe (the GUID-named one) is created by the child itself.
const spawnPipeName = `\\.\pipe\openrelay-spawn`

// spawnSDDL grants GENERIC_ALL to SYSTEM and BUILTIN\Users: the RPC
// caller is a console-session process (the agent child), the service
// is SYSTEM. Caller identity is verified beyond the SDDL.
const spawnSDDL = "D:P(A;;GA;;;SY)(A;;GA;;;BU)"

// spawnRequest is one RPC: place a capture helper in session wtsID,
// wired back to the caller's GUID pipe.
type spawnRequest struct {
	Op      string `json:"op"`
	Session uint32 `json:"session"`
	Parent  string `json:"parent"`
}

// spawnReply is the newline-JSON answer.
type spawnReply struct {
	OK  bool   `json:"ok"`
	PID uint32 `json:"pid,omitempty"`
	Err string `json:"err,omitempty"`
}

// helperPipeRe bounds what the service is willing to spawn toward: the
// child's GUID-named helper pipe (unguessable per session view).
var helperPipeRe = regexp.MustCompile(
	`^\\\.\\pipe\\openrelay-helper-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

var (
	modkernel32                     = windows.NewLazySystemDLL("kernel32.dll")
	procCreateNamedPipeW            = modkernel32.NewProc("CreateNamedPipeW")
	procConnectNamedPipe            = modkernel32.NewProc("ConnectNamedPipe")
	procDisconnectNamedPipe         = modkernel32.NewProc("DisconnectNamedPipe")
	procFlushFileBuffers            = modkernel32.NewProc("FlushFileBuffers")
	procGetNamedPipeClientProcessId = modkernel32.NewProc("GetNamedPipeClientProcessId")
	procReadFile                    = modkernel32.NewProc("ReadFile")
	procWriteFile                   = modkernel32.NewProc("WriteFile")
)

// Named-pipe open/mode bits (winntr.h): PIPE_ACCESS_DUPLEX, byte type
// and read mode, blocking waits — all others are zero.
const (
	pipeAccessDuplex     = 0x00000003
	pipeUnlimitedInst    = 0x000000ff
	spawnBufSize         = 4096
	spawnMaxConns        = 8
	spawnMaxRequestBytes = 8 * 1024
)

// serveSpawns runs the spawn RPC loop; it never returns. workerLog is
// the log file the spawned helpers are pointed at.
func serveSpawns(workerLog string, log *slog.Logger) {
	sd, err := windows.SecurityDescriptorFromString(spawnSDDL)
	if err != nil {
		log.Error("spawn service: bad SDDL", "err", err)
		return
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	self := selfImage()
	desktop, _ := windows.UTF16PtrFromString(`WinSta0\Default`)
	log.Info("spawn service listening", "pipe", spawnPipeName)
	sem := make(chan struct{}, spawnMaxConns)
	for {
		name16, _ := windows.UTF16PtrFromString(spawnPipeName)
		h, _, callErr := procCreateNamedPipeW.Call(
			uintptr(unsafe.Pointer(name16)),
			pipeAccessDuplex,
			0, // PIPE_TYPE_BYTE | PIPE_READMODE_BYTE | PIPE_WAIT
			pipeUnlimitedInst,
			spawnBufSize, spawnBufSize,
			0, // default timeout
			uintptr(unsafe.Pointer(sa)))
		if h == uintptr(windows.InvalidHandle) {
			log.Error("spawn service: create pipe failed", "err", callErr)
			time.Sleep(2 * time.Second)
			continue
		}
		sem <- struct{}{} // bound slow/dropped clients
		go func(h uintptr) {
			defer func() { <-sem }()
			handleSpawn(h, self, workerLog, desktop, log)
		}(h)
	}
}

// setUIAccess flags the helper token so SendInput reaches the
// session's elevated windows (UIPI exemption for UIAccess tokens).
// Best-effort: a refused flag only narrows what the helper injects.
func setUIAccess(tok windows.Token, log *slog.Logger) {
	one := uint32(1)
	if err := windows.SetTokenInformation(tok, windows.TokenUIAccess,
		(*byte)(unsafe.Pointer(&one)), 4); err != nil {
		log.Debug("spawn service: set UIAccess", "err", err)
	}
}

// handleSpawn serves one spawn connection end to end.
func handleSpawn(h uintptr, self, workerLog string, desktop *uint16, log *slog.Logger) {
	defer func() {
		_, _, _ = procFlushFileBuffers.Call(h)
		_, _, _ = procDisconnectNamedPipe.Call(h)
		_ = windows.CloseHandle(windows.Handle(h))
	}()
	r1, _, e := procConnectNamedPipe.Call(h, 0)
	if r1 == 0 && e != windows.ERROR_PIPE_CONNECTED {
		log.Debug("spawn connect failed", "err", e)
		return
	}
	var pid uint32
	if r1, _, e := procGetNamedPipeClientProcessId.Call(h, uintptr(unsafe.Pointer(&pid))); r1 == 0 {
		log.Debug("spawn client pid unknown", "err", e)
		return
	}
	// Caller identity: only this agent binary may ask for spawns.
	if !clientIsSelf(pid, self) {
		log.Warn("spawn request denied: caller is not the agent", "pid", pid)
		writeSpawnReply(h, spawnReply{Err: "spawn-denied"})
		return
	}
	line, err := readPipeLine(h, spawnMaxRequestBytes)
	if err != nil {
		log.Debug("spawn request read failed", "err", err)
		return
	}
	var req spawnRequest
	if err := json.Unmarshal(line, &req); err != nil {
		writeSpawnReply(h, spawnReply{Err: "bad-request"})
		return
	}
	if req.Op != "spawn" {
		writeSpawnReply(h, spawnReply{Err: "bad-op"})
		return
	}
	if !helperPipeRe.MatchString(req.Parent) {
		writeSpawnReply(h, spawnReply{Err: "bad-parent"})
		return
	}
	// The session must have a logged-on user to capture.
	var tok windows.Token
	if err := windows.WTSQueryUserToken(req.Session, &tok); err != nil {
		// "not viewable" is the wire contract: the parent maps it to a
		// clean no-session denial (session logged off / no user).
		writeSpawnReply(h, spawnReply{Err: "not viewable: session has no user"})
		return
	}
	defer func() { _ = tok.Close() }()
	// High integrity + UIAccess on the duplicated token: the helper's
	// SendInput reaches the session's elevated windows (the console
	// child agent gets the same treatment in the supervisor).
	helperTok := tok
	if dup, ok := elevateToken(tok); ok {
		defer func() { _ = dup.Close() }()
		helperTok = dup
	} else {
		log.Debug("spawn service: elevate failed; medium-IL helper", "session", req.Session)
	}
	setUIAccess(helperTok, log)

	var env *uint16
	if err := windows.CreateEnvironmentBlock(&env, helperTok, false); err != nil {
		log.Warn("spawn service: env block", "err", err)
		writeSpawnReply(h, spawnReply{Err: "spawn-failed: env"})
		return
	}
	defer func() { _ = windows.DestroyEnvironmentBlock(env) }()

	cmd := fmt.Sprintf(`"%s" -capture-worker -parent %s -log-file "%s"`,
		self, req.Parent, workerLog)
	cmd16, err := windows.UTF16PtrFromString(cmd)
	if err != nil {
		writeSpawnReply(h, spawnReply{Err: "spawn-failed: cmdline"})
		return
	}
	si := &windows.StartupInfo{Desktop: desktop}
	si.Cb = uint32(unsafe.Sizeof(*si))
	pi := new(windows.ProcessInformation)
	err = windows.CreateProcessAsUser(
		helperTok,
		nil, // lpApplicationName: the command line carries it quoted
		cmd16,
		nil, nil,
		false, // bInheritHandles: the helper reaches the parent via the pipe
		windows.CREATE_UNICODE_ENVIRONMENT|windows.CREATE_NO_WINDOW,
		env,
		nil, // current directory
		si, pi)
	if err != nil {
		log.Warn("spawn service: create process", "session", req.Session, "err", err)
		writeSpawnReply(h, spawnReply{Err: "spawn-failed: " + err.Error()})
		return
	}
	_ = windows.CloseHandle(pi.Thread)
	defer func() { _ = windows.CloseHandle(pi.Process) }()
	log.Info("spawned capture helper", "session", req.Session, "pid", pi.ProcessId,
		"parent", req.Parent)
	writeSpawnReply(h, spawnReply{OK: true, PID: pi.ProcessId})
}

// writeSpawnReply sends one newline-JSON reply (best-effort).
func writeSpawnReply(h uintptr, rep spawnReply) {
	b, err := json.Marshal(rep)
	if err != nil {
		return
	}
	b = append(b, '\n')
	_ = writePipeAll(h, b)
}

// clientIsSelf reports whether pid is another copy of THIS executable
// (same resolved image path, case-insensitive like the filesystem).
func clientIsSelf(pid uint32, self string) bool {
	hp, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(hp) }()
	b := make([]uint16, 1024)
	n := uint32(len(b))
	if err := windows.QueryFullProcessImageName(hp, 0, &b[0], &n); err != nil {
		return false
	}
	img := windows.UTF16ToString(b[:n])
	if r, err := filepath.EvalSymlinks(img); err == nil {
		img = r
	}
	return strings.EqualFold(img, self)
}

// selfImage resolves this binary's canonical path.
func selfImage() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return exe
}

// readPipeLine reads one newline-terminated request (sync pipe I/O).
func readPipeLine(h uintptr, max int) ([]byte, error) {
	var out []byte
	buf := make([]byte, 512)
	for len(out) < max {
		var done uint32
		r1, _, e := procReadFile.Call(h,
			uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)),
			uintptr(unsafe.Pointer(&done)), 0)
		if r1 == 0 {
			if len(out) > 0 {
				break // short request without newline; try to parse it
			}
			return nil, fmt.Errorf("read pipe: %w", e)
		}
		out = append(out, buf[:done]...)
		if i := bytes.IndexByte(out, '\n'); i >= 0 {
			return bytes.TrimRight(out[:i], "\r"), nil
		}
	}
	if len(out) >= max {
		return nil, fmt.Errorf("spawn request too long")
	}
	return bytes.TrimRight(out, "\r\n"), nil
}

// writePipeAll writes the whole buffer to the pipe.
func writePipeAll(h uintptr, b []byte) error {
	var done uint32
	r1, _, e := procWriteFile.Call(h,
		uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)),
		uintptr(unsafe.Pointer(&done)), 0)
	if r1 == 0 {
		return fmt.Errorf("write pipe: %w", e)
	}
	if done != uint32(len(b)) {
		return fmt.Errorf("write pipe: short write %d/%d", done, len(b))
	}
	return nil
}
