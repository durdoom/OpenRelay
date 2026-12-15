// install.go serves the Windows agent installer script at /install.ps1:
// one idempotent script usable as a GPO startup script, a WinRM remote
// command, or a plain local one-liner. The server's URLs are baked in
// from the request Host, so any deployment works without configuration.
package httpapi

import (
	"io"
	"net/http"
	"strings"
)

// installScriptTmpl is the /install.ps1 body; __BASE__ and __WS__ are
// replaced with scheme://host values derived from the request. Kept
// PowerShell 5.1-compatible (no ternaries, -UseBasicParsing) because the
// targets are stock Windows.
const installScriptTmpl = `# OpenRelay agent installer for Windows. Works as a GPO startup script,
# a WinRM remote command, or a plain local one-liner. Idempotent: when the
# OpenRelayAgent service already exists it exits 0 without changes, so it
# is safe to re-run at every boot. Updates and crash restarts are the
# agent's own job (ADR-011). Uninstall: powershell -File install.ps1 -Uninstall
param(
    [string]$Mode = "managed",
    [switch]$Uninstall
)
$ErrorActionPreference = 'Stop'
$svc = 'OpenRelayAgent'
$dir = Join-Path $env:ProgramData 'OpenRelay'
if ($Uninstall) {
    Stop-Service $svc -Force -ErrorAction SilentlyContinue
    & sc.exe delete $svc | Out-Null
    Remove-Item -Recurse -Force $dir -ErrorAction SilentlyContinue
    exit 0
}
if (Get-Service $svc -ErrorAction SilentlyContinue) { exit 0 }
$arch = 'amd64'
if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { $arch = 'arm64' }
New-Item -ItemType Directory -Force $dir | Out-Null
$exe = Join-Path $dir 'openrelay-agent.exe'
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
Invoke-WebRequest -UseBasicParsing ('__BASE__/dl/openrelay-agent-windows-' + $arch + '.exe') -OutFile $exe
New-Service -Name $svc -DisplayName 'OpenRelay Agent' -StartupType Automatic -BinaryPathName "$exe -server __WS__ -state $dir\state -mode $Mode"
New-NetFirewallRule -DisplayName 'OpenRelay Agent' -Direction Inbound -Program $exe -Action Allow -ErrorAction SilentlyContinue | Out-Null
& sc.exe failure $svc reset= 86400 actions= restart/5000/restart/5000/restart/5000 | Out-Null
Start-Service $svc
Write-Output "OpenRelay agent installed as service $svc"
`

// InstallScriptFor renders /install.ps1 for the given host, choosing
// ws/https schemes when the deployment serves TLS — the admin remote
// deploy endpoint reuses it to hand the target the exact same installer.
func InstallScriptFor(host string, tls bool) string {
	scheme, wsScheme := "http", "ws"
	if tls {
		scheme, wsScheme = "https", "wss"
	}
	if host == "" {
		host = "127.0.0.1"
	}
	body := strings.ReplaceAll(installScriptTmpl, "__BASE__", scheme+"://"+host)
	return strings.ReplaceAll(body, "__WS__", wsScheme+"://"+host+"/ws")
}

// requestScheme reports the scheme the CLIENT used. r.TLS only covers
// direct TLS; behind a TLS-terminating reverse proxy the hop is plain
// HTTP and the proxy declares the outside scheme in X-Forwarded-Proto
// (Nginx Proxy Manager, Caddy, traefik all set it). Trusting the header
// is safe here: it only selects which URLs get baked into the installer
// a client already successfully fetched.
func requestScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	if xf := r.Header.Get("X-Forwarded-Proto"); xf != "" {
		first := strings.TrimSpace(strings.Split(xf, ",")[0])
		if strings.EqualFold(first, "https") {
			return "https"
		}
	}
	return "http"
}

// handleInstallScript renders /install.ps1 for this request's host.
func handleInstallScript() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body := InstallScriptFor(r.Host, requestScheme(r) == "https")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, body)
	}
}
