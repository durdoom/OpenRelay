// Package remotedeploy installs the OpenRelay agent service on a remote
// Windows host over WinRM (ADR-014). When the target has WinRM disabled,
// the deployer bootstraps it first through the operator's admin
// credentials over WMI/DCOM (a local PowerShell Invoke-CimMethod from
// the hub — a Windows hub, since it shells out to powershell.exe). The
// installer itself is the same idempotent /install.ps1 script the hub
// serves: download from /dl, service, firewall, start.
package remotedeploy

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/masterzen/winrm"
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

// New builds the production deployer: masterzen/winrm NTLM client and
// the local-PowerShell WMI bootstrapper.
func New() *Deployer {
	return &Deployer{
		newRunner: func(host, user, pass string) Runner {
			return &winrmRunner{host: host, user: user, pass: pass}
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
		return fail("install", fmt.Sprintf("exit %d err=%v stderr=%s", exit, err, tail(stderr, 300)))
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
	_, _, exit, err := runner.RunPS(`Write-Output ok`)
	if err != nil {
		return nil, tail(strings.TrimSpace(err.Error()), 200)
	}
	if exit != 0 {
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

// winrmRunner adapts masterzen/winrm: RunPSWithContext encodes each
// script as an -EncodedCommand (base64 UTF-16LE), so no quoting layer
// can mangle the installer. HTTP listener (5985) with NTLM auth; the
// dial timeout bounds reachability, the per-operation WSMan timeout
// bounds each poll, and the context bounds the whole command.
type winrmRunner struct {
	host, user, pass string
}

func (w *winrmRunner) RunPS(script string) (string, string, int, error) {
	ep := winrm.NewEndpoint(w.host, 5985, false, false, nil, nil, nil, 15*time.Second)
	params := winrm.NewParameters("PT120S", "en-US", 153600)
	client, err := winrm.NewClientWithParameters(ep, w.user, w.pass, params)
	if err != nil {
		return "", "", 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	return client.RunPSWithContext(ctx, script)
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
$null = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -ComputerName ` + psSingleQuote(host) + ` -Credential $cred -ErrorAction Stop
Start-Sleep -Seconds 2
$r = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -ComputerName ` + psSingleQuote(host) + ` -Credential $cred -Arguments @{CommandLine = 'powershell -NoProfile -ExecutionPolicy Bypass -Command "Enable-PSRemoting -Force -SkipNetworkProfileCheck"'} -ErrorAction Stop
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
