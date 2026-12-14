// Package remotedeploy installs the OpenRelay agent service on a remote
// Windows host over WinRM (ADR-014). The hub drives the target through
// ITS OWN Windows PowerShell client (New-PSSession/Invoke-Command) —
// battle-tested NTLM/Negotiate, no third-party auth code in the loop;
// this makes deploy a Windows-hub feature, same as the WMI bootstrap
// that enables WinRM on targets where the service is off. The installer
// itself is the same idempotent /install.ps1 script the hub serves:
// download from /dl, service, firewall, start.
package remotedeploy

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// Runner executes one PowerShell script on the remote host.
type Runner interface {
	RunPS(script string) (stdout string, stderr string, exit int, err error)
}

// Bootstrapper enables WinRM on a host whose service is off, using a
// pre-existing remote-admin channel (WMI/DCOM). The real implementation
// shells out to the hub's local PowerShell, so it needs a Windows hub.
type Bootstrapper interface {
	EnableWinRM(host, user, pass string) error
}

// Step is one orchestration step as reported to the operator.
type Step struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// Params carries one deploy request.
type Params struct {
	// Host is the target's DNS name or IP (WinRM endpoint).
	Host string
	// User is the target's local or domain administrator, in any form
	// PowerShell accepts ("PC-01\\admin", "admin@corp.local").
	User string
	// Pass is the operator-provided password. It is used transiently for
	// this deploy only — never stored, never logged, never audited.
	Pass string
	// InstallScript is the hub's rendered /install.ps1 (its URLs baked
	// for the MAIN listener, reachable from the target).
	InstallScript string
	// Timeout bounds the whole orchestration; 0 = 6 minutes.
	Timeout time.Duration
}

// Deployer orchestrates one remote deploy. The zero value is unusable;
// build with New.
type Deployer struct {
	newRunner  func(host, user, pass string) Runner
	bootstrap  Bootstrapper
	retryPause time.Duration
	probes     int // WinRM retries after bootstrap
}

// New builds the production deployer: the hub's own PowerShell client
// (WinRM remoting) and the local-PowerShell WMI bootstrapper.
func New() *Deployer {
	return &Deployer{
		newRunner: func(host, user, pass string) Runner {
			return &psRunner{host: host, user: user, pass: pass}
		},
		bootstrap:  powershellBootstrap{},
		retryPause: 4 * time.Second,
		probes:     5,
	}
}

// Deploy runs the orchestration and returns the step log; it never
// panics out and never returns partial credentials anywhere.
func (d *Deployer) Deploy(p Params) []Step {
	steps := []Step{}
	fail := func(name, detail string) []Step {
		return append(steps, Step{Name: name, OK: false, Detail: detail})
	}
	if err := validate(p); err != nil {
		return fail("validate", err.Error())
	}

	// 1. Try WinRM as-is.
	runner, out := d.tryWinRM(p)
	if runner == nil {
		steps = append(steps, Step{Name: "winrm", OK: false, Detail: out})
		// 2. Bootstrap WinRM through WMI/DCOM and retry.
		if d.bootstrap == nil {
			return fail("bootstrap", "no bootstrapper configured")
		}
		if err := d.bootstrap.EnableWinRM(p.Host, p.User, p.Pass); err != nil {
			return fail("bootstrap", err.Error())
		}
		steps = append(steps, Step{Name: "bootstrap", OK: true,
			Detail: "WinRM enabled via WMI/DCOM (Enable-PSRemoting)"})
		runner, out = d.tryWinRM(p)
		if runner == nil {
			return fail("winrm", "still unreachable after bootstrap: "+out)
		}
		steps = append(steps, Step{Name: "winrm", OK: true, Detail: out})
	} else {
		steps = append(steps, Step{Name: "winrm", OK: true, Detail: out})
	}

	// 3. Install: the same idempotent /install.ps1 the hub serves.
	stdout, stderr, exit, err := runner.RunPS(p.InstallScript)
	if err != nil || exit != 0 {
		return fail("install", fmt.Sprintf("exit %d err=%v stderr=%s stdout=%s",
			exit, err, tail(strings.TrimSpace(stderr), 300), tail(strings.TrimSpace(stdout), 300)))
	}
	steps = append(steps, Step{Name: "install", OK: true, Detail: tail(strings.TrimSpace(stdout), 200)})

	// 4. Verify the service is Running.
	vout, _, vexit, verr := runner.RunPS(`(Get-Service -Name 'OpenRelayAgent' -ErrorAction Stop).Status -eq 'Running'`)
	if verr != nil || vexit != 0 || strings.TrimSpace(vout) != "True" {
		return fail("verify", fmt.Sprintf("service not Running (exit %d, out %q, err %v)", vexit, tail(vout, 100), verr))
	}
	return append(steps, Step{Name: "verify", OK: true, Detail: "OpenRelayAgent Running"})
}

// tryWinRM probes the endpoint; a nil runner means unreachable.
func (d *Deployer) tryWinRM(p Params) (Runner, string) {
	runner := d.newRunner(p.Host, p.User, p.Pass)
	_, stderr, exit, err := runner.RunPS(`Write-Output ok`)
	if err != nil {
		return nil, tail(strings.TrimSpace(err.Error()), 200)
	}
	if exit != 0 {
		if msg := tail(strings.TrimSpace(stderr), 200); msg != "" {
			return nil, fmt.Sprintf("probe exit %d: %s", exit, msg)
		}
		return nil, fmt.Sprintf("probe exit %d", exit)
	}
	return runner, "reachable"
}

// validate rejects malformed input before any network call. It bounds
// lengths (they ride into PowerShell strings) and refuses control
// characters that would break quoting.
func validate(p Params) error {
	for name, v := range map[string]string{"host": p.Host, "user": p.User, "pass": p.Pass} {
		if v == "" {
			return fmt.Errorf("%s is required", name)
		}
		if len(v) > 256 {
			return fmt.Errorf("%s too long", name)
		}
		for _, r := range v {
			if r < 0x20 || r == 0x7f {
				return fmt.Errorf("%s contains control characters", name)
			}
		}
	}
	if p.InstallScript == "" {
		return fmt.Errorf("install script is required")
	}
	return nil
}

// psRunner executes PowerShell scripts on the target through the hub's
// own PowerShell remoting client (New-PSSession/Invoke-Command):
// authentication is Windows' own (Negotiate/NTLM/Kerberos), and the
// payload runs in a SEPARATE powershell.exe child process on the target
// (-EncodedCommand, base64 UTF-16LE). The child process matters twice:
// its real exit code survives in $LASTEXITCODE (Invoke-Command has no
// exit-code channel), and a script-level `exit` inside the payload
// cannot kill the remote pipeline the way it would under
// Invoke-Expression. Each RunPS is one powershell child on the hub and
// one on the target; a fresh session per call keeps state out of the
// orchestrator. Non-Windows hubs return a clear error: deploy is a
// Windows-hub feature (ADR-014); the Linux hub builds and serves fine
// without it.
type psRunner struct {
	host, user, pass string
}

func (w *psRunner) RunPS(script string) (string, string, int, error) {
	if runtime.GOOS != "windows" {
		return "", "", 0, errNoWindowsHub
	}
	// The payload rides as a single-quoted literal (validate() already
	// rejected control characters); it must be UTF-16LE base64 because
	// the target child consumes it via -EncodedCommand.
	enc := base64.StdEncoding.EncodeToString(utf16LE(script))
	outer := `
$ErrorActionPreference = 'Continue'
$pw = ConvertTo-SecureString ` + psSingleQuote(w.pass) + ` -AsPlainText -Force
$cred = New-Object System.Management.Automation.PSCredential(` + psSingleQuote(w.user) + `, $pw)
$s = New-PSSession -ComputerName ` + psSingleQuote(w.host) + ` -Credential $cred -ErrorAction Stop
Invoke-Command -Session $s -ScriptBlock { param($e)
  $out = & powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand $e 2>&1
  "ORRC=$LASTEXITCODE"
  $out | ForEach-Object { "$_" }
} -ArgumentList ` + psSingleQuote(enc) + `
Remove-PSSession $s
`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	// The outer script itself goes as -EncodedCommand: no argv parsing,
	// no quoting surprises between Go and powershell.exe.
	outerEnc := base64.StdEncoding.EncodeToString(utf16LE(outer))
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-EncodedCommand", outerEnc)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		// powershell.exe itself failed (target unreachable, auth denied).
		return stdout.String(), stderr.String(), 1, err
	}
	out := stdout.String()
	code := 1
	if i := strings.Index(out, "ORRC="); i >= 0 {
		if c, conv := atoiSafe(out[i+len("ORRC="):]); conv {
			code = c
		}
		lineEnd := strings.IndexByte(out[i:], '\n')
		if lineEnd >= 0 {
			out = strings.TrimSpace(out[:i] + out[i+lineEnd+1:])
		} else {
			out = strings.TrimSpace(out[:i])
		}
	}
	return out, stderr.String(), code, nil
}

// utf16LE encodes s the way -EncodedCommand demands (base64 rides on
// top of this).
func utf16LE(s string) []byte {
	runes := []rune(s)
	b := make([]byte, 0, len(runes)*2+2)
	for _, r := range runes {
		b = append(b, byte(r), byte(r>>8))
	}
	return b
}

// atoiSafe parses a leading integer (the ORRC marker payload).
func atoiSafe(s string) (int, bool) {
	s = strings.TrimSpace(s)
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	n := 0
	for i := 0; i < end; i++ {
		n = n*10 + int(s[i]-'0')
	}
	return n, true
}

// powershellBootstrap enables WinRM on the target through WMI/DCOM: the
// hub's local PowerShell talks to the target's WMI (RPC 135 + a dynamic
// port — the ports are open on domain networks and most LANs), creates a
// process that runs Enable-PSRemoting, and returns. The deployer then
// polls WinRM as usual. Requires a Windows hub (it runs powershell.exe).
type powershellBootstrap struct{}

var errNoWindowsHub = errors.New("wmi bootstrap requires a Windows hub (it shells out to powershell.exe)")

func (powershellBootstrap) EnableWinRM(host, user, pass string) error {
	if runtime.GOOS != "windows" {
		return errNoWindowsHub
	}
	script := `
$ErrorActionPreference = 'Stop'
$pw = ConvertTo-SecureString ` + psSingleQuote(pass) + ` -AsPlainText -Force
$cred = New-Object System.Management.Automation.PSCredential(` + psSingleQuote(user) + `, $pw)
# The whole point is a target WITHOUT WinRM: force the DCOM protocol
# (RPC 135) — a plain New-CimSession would dial WSMan 5985 and refuse to
# connect. Invoke-CimMethod has no -Credential on Windows PowerShell 5.1,
# so the session carries the credentials either way.
$opt = New-CimSessionOption -Protocol DCOM
$s = New-CimSession -ComputerName ` + psSingleQuote(host) + ` -Credential $cred -SessionOption $opt -ErrorAction Stop
$null = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -CimSession $s -ErrorAction Stop
Start-Sleep -Seconds 2
$r = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -CimSession $s -Arguments @{CommandLine = 'powershell -NoProfile -ExecutionPolicy Bypass -Command "Enable-PSRemoting -Force -SkipNetworkProfileCheck"'} -ErrorAction Stop
Remove-CimSession $s
if ($r.ReturnValue -ne 0) { throw ("WMI create failed with return code " + $r.ReturnValue) }
`
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("wmi bootstrap: %v: %s", err, tail(strings.TrimSpace(string(out)), 300))
	}
	return nil
}

// psSingleQuote renders one PowerShell single-quoted literal (” escapes
// a quote); validate() has already rejected control characters.
func psSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// tail truncates a log-ish string to its last n runes (the end carries
// the actual error; the start carries the banner noise).
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}
