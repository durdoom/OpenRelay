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
func supervise(ctx context.Context, logFile string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}

	childArgs := append([]string{}, os.Args[1:]...)
	if logFile != "" && !hasFlag(childArgs, "-log-file") {
		childArgs = append(childArgs, "-log-file", logFile)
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
			c, err := spawnChild(exe, cmdline, userSession, job)
			if err != nil {
				if wantUser {
					userSession.close()
				}
				if backoff == 0 {
					backoff = time.Second
				} else {
					backoff *= 2
					if backoff > maxBackoff {
						backoff = maxBackoff
					}
				}
				continue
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
		if err := windows.CreateProcessAsUser(
			user.tok, nil, cmdlinePtr, nil, nil, false,
			flags, envBlock, nil, si, pi,
		); err != nil {
			return nil, fmt.Errorf("create user-session child: %w", err)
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
// keep writing files the service (SYSTEM) created. Best-effort: a fresh
// deployment dir created by the admin usually already inherits enough.
func grantUsersModify(dir string) {
	if dir == "" {
		return
	}
	cmd := exec.Command("icacls", dir, "/grant", "*S-1-5-32-545:(OI)(CI)M")
	_ = cmd.Run() // failure is logged by the child if it matters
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
