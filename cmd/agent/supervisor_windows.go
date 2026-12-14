//go:build windows

// Supervisor: the service payload. Session 0 has no desktop, so a client
// running inside the service captures a black screen (GDI BitBlt of the
// service's own window station) and SendInput never reaches the user.
// Instead of running the client in-process, the service supervises exactly
// one child agent process and places it in the active console session when
// a user is logged on (RustDesk-style). With nobody logged on the child
// runs in session 0, keeping files/terminal alive; at logon the supervisor
// switches the child into the user session. The hub sees one connection
// per device either way — the child's — so no protocol changes.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	pollInterval   = 2 * time.Second
	maxBackoff     = 30 * time.Second
	stableChildFor = time.Minute // a child alive this long resets the backoff
)

// supervise runs until ctx is done (service stop), keeping one child agent
// alive in the best available session. server/state/password and the rest
// of the deployment flags come through args verbatim; logFile is the
// resolved child log target appended when the deployment didn't set one.
// log is the service log: every spawn failure lands here (a silent spawn
// loop cost a whole debugging session — never again).
func supervise(ctx context.Context, logFile string, log *slog.Logger) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}
	// The child runs from a sidecar copy, not from this binary: SCM
	// keeps handles on the service image, so the auto-update's swap
	// (ADR-011) could never rename it in place. The supervisor swaps
	// the sidecar instead - staged by the child as agent.exe.new -
	// while nothing maps it, then spawns the new build.
	childExe := filepath.Join(filepath.Dir(exe), "agent.exe")

	childArgs := append([]string{}, os.Args[1:]...)
	if logFile != "" && !hasFlag(childArgs, "-log-file") {
		childArgs = append(childArgs, "-log-file", logFile)
	}
	// The child is allowed to self-update (ADR-011): swap the binary
	// and exit, and this loop respawns it onto the new build.
	if !hasFlag(childArgs, "-supervised") {
		childArgs = append(childArgs, "-supervised")
	}
	cmdline := quoteForCreateProcess(childArgs)

	// The child inherits the state dir; files created by the service
	// (session 0, SYSTEM) must stay writable by the user-session child
	// so password.json and agent.log survive the session switch.
	grantUsersModify(filepath.Dir(logFile))

	// Kill-on-close job: every child is assigned to it, so a hard-killed
	// supervisor (Stop-Process on the service, crash) cannot leave an
	// orphan holding the state dir or the agent binary — the OS closes
	// the job handle and terminates the child.
	job, err := newKillOnCloseJob()
	if err != nil {
		return fmt.Errorf("create job object: %w", err)
	}
	defer job.close()

	var (
		child     *childProc
		childMode string // "user" or "system"
		spawnedAt time.Time
		backoff   time.Duration
	)
	defer func() {
		if child != nil {
			_ = child.kill()
		}
	}()

	for {
		// Reap a self-exited child (update exit, crash): pollExited is
		// cheap (single non-blocking wait) and the loop is the only
		// place that notices — nothing else watches the child handle.
		if child != nil && !child.exited {
			child.pollExited()
		}
		// Desired placement: user session when one is logged on.
		userSession := consoleUserSession()
		wantUser := userSession != nil
		if wantUser != childMode2Bool(childMode) || (child != nil && child.exited) {
			if child != nil && child.exited && time.Since(spawnedAt) > stableChildFor {
				backoff = 0
			}
			if child != nil {
				if !child.exited {
					_ = child.kill()
				}
				child = nil
			}
			if backoff > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(backoff):
				}
			}
			// A dead child may have staged an update (ADR-011); the
			// image is unmapped now, so the swap is plain renames.
			stagedSwap(childExe)
			ensureChildExe(exe, childExe)
			c, err := spawnChild(childExe, cmdline, userSession, job)
			if err != nil {
				if wantUser {
					userSession.close()
				}
				// An unrunnable sidecar (truncated copy, corrupt update)
				// would fail forever: CreateProcess rejects it with
				// ERROR_BAD_EXE_FORMAT before anything else can help.
				// One such failure is enough to know the image is bad —
				// rewrite it from this binary and try again.
				if isBadExeError(err) {
					log.Error("sidecar is not runnable; rewriting from the service image", "path", childExe)
					rewriteChildExe(exe, childExe)
				}
				if backoff == 0 {
					backoff = time.Second
					log.Error("child spawn failed (will retry with backoff)", "err", err.Error(), "mode", modeName(wantUser))
				} else {
					backoff *= 2
					if backoff > maxBackoff {
						backoff = maxBackoff
					}
					if backoff == maxBackoff {
						log.Error("child spawn still failing", "err", err.Error(), "backoff", backoff.String())
					}
				}
				continue
			}
			if backoff > 0 {
				log.Info("child spawned after backoff", "pid", c.pi.ProcessId, "mode", modeName(wantUser))
			} else {
				log.Info("child spawned", "pid", c.pi.ProcessId, "mode", modeName(wantUser))
			}
			backoff = 0
			child = c
			childMode = modeName(wantUser)
			spawnedAt = time.Now()
		} else if userSession != nil {
			// Same placement as before: release the token we only needed
			// for the spawn decision and the actual spawn.
			userSession.close()
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// childMode2Bool reports whether the mode string means "user session".
func childMode2Bool(mode string) bool { return mode == "user" }

func modeName(user bool) string {
	if user {
		return "user"
	}
	return "system"
}

func hasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == name || strings.HasPrefix(a, name+"=") {
			return true
		}
	}
	return false
}

// quoteForCreateProcess joins args into one command line the way
// CreateProcess expects (only quotes are ever special for our flags).
func quoteForCreateProcess(args []string) string {
	var b strings.Builder
	for i, a := range args {
		if i > 0 {
			b.WriteByte(' ')
		}
		if strings.ContainsAny(a, " \t") {
			b.WriteByte('"')
			b.WriteString(a)
			b.WriteByte('"')
		} else {
			b.WriteString(a)
		}
	}
	return b.String()
}

// consoleUserSession returns the active console session with a queryable
// user token, or nil when nobody is logged on at the console.
func consoleUserSession() *consoleSessionToken {
	sid := windows.WTSGetActiveConsoleSessionId()
	if sid == 0xFFFFFFFF {
		return nil
	}
	var tok windows.Token
	if err := windows.WTSQueryUserToken(sid, &tok); err != nil {
		return nil
	}
	return &consoleSessionToken{sid: sid, tok: tok}
}

type consoleSessionToken struct {
	sid uint32
	tok windows.Token
}

func (s *consoleSessionToken) close() { _ = s.tok.Close() }

// ensureChildExe materialises the sidecar copy the child runs from.
// Only first-run (or corrupted) copies are rewritten from this binary:
// an existing sidecar may be NEWER than the supervisor (the child's
// self-update swapped it in), and clobbering it would destroy the
// update the supervisor itself cannot yet see.
func ensureChildExe(self, childExe string) {
	if okChildExe(childExe) {
		return
	}
	rewriteChildExe(self, childExe)
}

// rewriteChildExe overwrites the sidecar from the service image. Used
// on first run and as self-healing when the current sidecar cannot be
// executed at all (a fresh file picks up the state dir's ACLs, so the
// user-session spawn keeps its execute right).
func rewriteChildExe(self, childExe string) {
	data, err := os.ReadFile(self)
	if err != nil {
		return
	}
	_ = os.WriteFile(childExe, data, 0o755)
}

// isBadExeError reports whether the spawn error means the sidecar image
// itself is not executable (Windows: ERROR_BAD_EXE_FORMAT "%1 is not a
// valid Win32 application").
func isBadExeError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "not a valid Win32 application")
}

// okChildExe reports whether the sidecar looks like a runnable binary.
func okChildExe(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil || len(b) < 2 {
		return false
	}
	// PE header check: a truncated copy must not keep the job alive.
	return b[0] == 'M' && b[1] == 'Z'
}

// stagedSwap applies a child-staged update: agent.exe.new -> agent.exe,
// with the old build kept briefly as .old so a failed second rename
// rolls back. Best-effort: on any error the next spawn just runs the
// old build and the child will stage the update again.
func stagedSwap(childExe string) {
	staged := childExe + ".new"
	if _, err := os.Stat(staged); err != nil {
		return
	}
	old := childExe + ".old"
	_ = os.Remove(old)
	if err := os.Rename(childExe, old); err == nil {
		if err := os.Rename(staged, childExe); err != nil {
			_ = os.Rename(old, childExe) // roll back; run the old build
		}
	}
	_ = os.Remove(staged)
	_ = os.Remove(old)
}

// childProc is one supervised agent process.
type childProc struct {
	pi     windows.ProcessInformation
	exited bool
}

func spawnChild(exe, cmdline string, user *consoleSessionToken, job *jobObject) (*childProc, error) {
	// CREATE_NO_WINDOW keeps the headless console child invisible in the
	// user session; the child mirrors its logs through -log-file.
	const flags = windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NO_WINDOW
	// Without STARTF_USESTDHANDLES the child gets no stdio at all —
	// logging.New writes to stderr, whose writes fail harmlessly (the
	// failover writer keeps the log file alive).
	si := &windows.StartupInfo{}
	pi := &windows.ProcessInformation{}
	cmdlinePtr, err := windows.UTF16PtrFromString(exe + ` ` + cmdline)
	if err != nil {
		return nil, err
	}
	if user != nil {
		defer user.close()
		var envBlock *uint16
		if err := windows.CreateEnvironmentBlock(&envBlock, user.tok, true); err != nil {
			return nil, fmt.Errorf("create environment block: %w", err)
		}
		defer func() { _ = windows.DestroyEnvironmentBlock(envBlock) }()
		desktop, err := windows.UTF16PtrFromString(`WinSta0\Default`)
		if err != nil {
			return nil, err
		}
		si.Desktop = desktop
		// Run the child with high integrity: the UAC-filtered session
		// token is medium IL, and Windows silently drops SendInput from a
		// medium-IL process into elevated windows — remote control dies
		// whenever the host user focuses an admin console. Duplicating the
		// token and raising the mandatory label needs the service's
		// SeTcbPrivilege; falling back to the plain token keeps the
		// session alive (minus input into elevated apps) if it fails.
		runTok, elevated := elevateToken(user.tok)
		if runTok != user.tok {
			defer func() { _ = runTok.Close() }()
		}
		if err := windows.CreateProcessAsUser(
			runTok, nil, cmdlinePtr, nil, nil, false,
			flags, envBlock, nil, si, pi,
		); err != nil {
			return nil, fmt.Errorf("create user-session child (elevated=%v): %w", elevated, err)
		}
	} else {
		if err := windows.CreateProcess(
			nil, cmdlinePtr, nil, nil, false, flags,
			nil, nil, si, pi,
		); err != nil {
			return nil, fmt.Errorf("create session-0 child: %w", err)
		}
	}
	// Assign first, exit-check later: from this moment the OS guarantees
	// the child dies with the supervisor even on a hard kill.
	if err := job.assign(pi.Process); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Process)
		_ = windows.CloseHandle(pi.Thread)
		return nil, fmt.Errorf("assign to job: %w", err)
	}
	return &childProc{pi: *pi}, nil
}

func (c *childProc) kill() error {
	_ = windows.TerminateProcess(c.pi.Process, 1)
	// Wait briefly so the port/handles settle before respawning.
	for i := 0; i < 20; i++ {
		if c.pollExited() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = windows.CloseHandle(c.pi.Process)
	_ = windows.CloseHandle(c.pi.Thread)
	return nil
}

func (c *childProc) pollExited() bool {
	if c.exited {
		return true
	}
	ev, err := windows.WaitForSingleObject(c.pi.Process, 0)
	if err == nil && ev == windows.WAIT_OBJECT_0 {
		c.exited = true
		return true
	}
	return false
}

// grantUsersModify widens the state dir ACL so the user-session child can
// keep writing files the service (SYSTEM) created. The (OI)(CI) grant
// covers files created from now on; existing files keep their old ACL,
// so they get an explicit grant too — a stale sidecar written by a
// different account yesterday must stay executable by today's user
// session. Best-effort: log nothing, the child logs what hurts.
func grantUsersModify(dir string) {
	if dir == "" {
		return
	}
	_ = exec.Command("icacls", dir, "/grant", "*S-1-5-32-545:(OI)(CI)M").Run()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			_ = exec.Command("icacls", filepath.Join(dir, e.Name()), "/grant", "*S-1-5-32-545:M").Run()
		}
	}
}

// jobObject wraps a kill-on-close job: assigned children are terminated
// by the kernel when the supervisor process dies, so a hard service kill
// cannot orphan them.
type jobObject struct{ h windows.Handle }

func newKillOnCloseJob() (*jobObject, error) {
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	info := &windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		h, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(info)), uint32(unsafe.Sizeof(*info)),
	); err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	return &jobObject{h: h}, nil
}

func (j *jobObject) assign(p windows.Handle) error {
	return windows.AssignProcessToJobObject(j.h, p)
}

func (j *jobObject) close() { _ = windows.CloseHandle(j.h) }

// elevateToken returns a duplicate of the session token with the mandatory
// label raised to high integrity, so the child's SendInput reaches elevated
// windows (an admin console otherwise silently swallows every key and
// click — UIPI). Raising another token's label needs the service's
// SeTcbPrivilege; when that fails the plain token keeps the session alive,
// just without input into elevated apps.
func elevateToken(base windows.Token) (windows.Token, bool) {
	var dup windows.Token
	if err := windows.DuplicateTokenEx(
		base, windows.TOKEN_ALL_ACCESS, nil,
		windows.SecurityImpersonation, windows.TokenPrimary, &dup,
	); err != nil {
		return base, false
	}
	sid, err := windows.CreateWellKnownSid(windows.WinHighLabelSid)
	if err != nil {
		_ = dup.Close()
		return base, false
	}
	lbl := windows.Tokenmandatorylabel{
		Label: windows.SIDAndAttributes{Sid: sid, Attributes: 0},
	}
	if err := windows.SetTokenInformation(
		dup, windows.TokenIntegrityLevel,
		(*byte)(unsafe.Pointer(&lbl)), uint32(unsafe.Sizeof(lbl)),
	); err != nil {
		_ = dup.Close()
		return base, false
	}
	return dup, true
}
