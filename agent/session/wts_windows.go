//go:build windows

package session

import (
	"fmt"
	"sort"
	"strconv"
	"unsafe"

	"golang.org/x/sys/windows"

	"openrelay/internal/signaling"
)

// Windows Terminal Services plumbing for session targeting: enumerate
// interactive login sessions (hello advertisement) and resolve an
// offer's session id to a WTS session id (offer routing). The live
// procs are package-level lazy handles; wtsapi32 needs no init.

var (
	modwts       = windows.NewLazySystemDLL("wtsapi32.dll")
	procEnum     = modwts.NewProc("WTSEnumerateSessionsW")
	procQuerySes = modwts.NewProc("WTSQuerySessionInformationW")
	procFreeMem  = modwts.NewProc("WTSFreeMemory")
	procUserTok  = modwts.NewProc("WTSQueryUserToken")
)

// wtsSessionInfoW mirrors WTS_SESSION_INFO: {SessionId, pWinStationName,
// State} — no username field here; the username comes from a separate
// WTSQuerySessionInformation per session.
type wtsSessionInfoW struct {
	SessionID      uint32
	WinStationName *uint16
	State          uint32
}

const (
	wtsUserName = 5 // WTS_INFO_CLASS: the session's logged-on user
	wtsListen   = 6 // WTS_CONNECTSTATE_CLASS: the RDP endpoint itself
)

// wtsStateName renders the WTS_CONNECTSTATE_CLASS values the picker
// shows; unknown states pass through as "unknown".
var wtsStateName = map[uint32]string{
	0: "active",
	1: "connected",
	2: "connect-query",
	3: "shadow",
	4: "disconnected",
	5: "idle",
	6: "listen",
	7: "reset",
	8: "down",
	9: "init",
}

// LoginSessions enumerates the machine's interactive OS login sessions:
// one entry per session, best-effort. WTSEnumerateSessions and the
// per-session username query work for plain users (no TCB); the
// listener pseudo-session and userless non-console sessions (session 0,
// logon-screen RDP) are skipped — nothing viewable there. The console
// keeps the stable id "console" (an offer's empty session field means
// the same thing).
func LoginSessions() []signaling.LoginSession {
	const wtsCurrentServer = 0
	var count uint32
	// info is declared unsafe.Pointer (not uintptr) on purpose: the API
	// writes the buffer pointer through its address, and only an
	// unsafe.Pointer-typed value may be read back as memory.
	var info unsafe.Pointer
	ret, _, _ := procEnum.Call(
		wtsCurrentServer, 0, 1, // Reserved, Version
		uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&count)),
	)
	if ret == 0 {
		return nil // no terminal services or access denied: nothing to advertise
	}
	defer func() { _, _, _ = procFreeMem.Call(uintptr(info)) }()

	out := make([]signaling.LoginSession, 0, count)
	for i := 0; i < int(count); i++ {
		e := (*wtsSessionInfoW)(unsafe.Add(info, uintptr(i)*unsafe.Sizeof(wtsSessionInfoW{})))
		station := utf16ToStr(e.WinStationName)
		if e.State == wtsListen { // the RDP endpoint itself, not a login
			continue
		}
		user := wtsSessionUser(e.SessionID)
		if user == "" && station != "Console" {
			// A userless non-console session is session 0 or a logon-
			// screen RDP session: not viewable through a helper.
			continue
		}
		state := "unknown"
		if s, ok := wtsStateName[e.State]; ok {
			state = s
		}
		id := strconv.FormatUint(uint64(e.SessionID), 10)
		if station == "Console" {
			id = "console"
			state = "active" // the console is what the default view streams
		}
		out = append(out, signaling.LoginSession{
			ID:    id,
			User:  user,
			State: state,
			Name:  station,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		// Console first (the default view), then by id.
		if (out[i].ID == "console") != (out[j].ID == "console") {
			return out[i].ID == "console"
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// wtsSessionUser returns the user logged into a session ("DOMAIN\\user"
// when resolvable) or "" (session 0, logon screens, query failures).
func wtsSessionUser(sessionID uint32) string {
	const wtsCurrentServer = 0
	var buf *uint16
	var n uint32
	ret, _, _ := procQuerySes.Call(
		wtsCurrentServer, uintptr(sessionID), wtsUserName,
		uintptr(unsafe.Pointer(&buf)), uintptr(unsafe.Pointer(&n)),
	)
	if ret == 0 {
		return ""
	}
	defer func() { _, _, _ = procFreeMem.Call(uintptr(unsafe.Pointer(buf))) }()
	return utf16ToStr(buf)
}

// ResolveSession maps an offer's session field to a WTS session id:
// "" / "console" → the active console session (the local fast path);
// a numeric id → that session when it exists and hosts a user (checked
// with WTSQueryUserToken, which needs SE_TCB_NAME — the probe runs in
// the SYSTEM service and the agent child, never in user code paths
// without it). The bool reports whether the target is the caller's own
// session: no capture helper needed then.
func ResolveSession(requested string) (uint32, bool, error) {
	own := windows.WTSGetActiveConsoleSessionId()
	if requested == "" || requested == "console" {
		return own, true, nil
	}
	n, err := strconv.ParseUint(requested, 10, 32)
	if err != nil {
		return 0, false, fmt.Errorf("session %q: not an id", requested)
	}
	if err := probeUserToken(uint32(n)); err != nil {
		return 0, false, fmt.Errorf("session %q: not viewable", requested)
	}
	return uint32(n), false, nil
}

// probeUserToken checks a session hosts a logged-in user (and thereby
// a capturable desktop). The token is closed immediately: the actual
// spawn queries its own token in the service process.
func probeUserToken(sessionID uint32) error {
	var tok windows.Token
	ret, _, callErr := procUserTok.Call(
		uintptr(sessionID), uintptr(unsafe.Pointer(&tok)),
	)
	if ret == 0 {
		return callErr
	}
	_ = tok.Close()
	return nil
}

// utf16ToStr reads a NUL-terminated UTF-16 string from WTS memory.
func utf16ToStr(p *uint16) string {
	if p == nil {
		return ""
	}
	return windows.UTF16PtrToString(p)
}
