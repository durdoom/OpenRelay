# Deploying agents

Three paths, same destination: the agent runs as a system service, boots
at startup, self-updates (ADR-011) and registers under its hostname
(TOFU, audited). Pick per machine — they mix freely.

## 0. Access model (ADR-012)

There is nothing to pre-configure per device: view access is the admin
TOTP token in the controller's browser. The deploy dialog's "GPO / fleet"
tab and this page are about **installation**, not authorization.

## 1. One-liner (one machine, you have its console)

Admin → `+ Add device` → pick OS and arch → copy the command → run it on
the target. Windows needs an elevated PowerShell; Linux/macOS use sudo.

## 2. install.ps1 — the idempotent Windows installer

The hub serves a single installer with the server's URLs baked in:

    http://<server>:<port>/install.ps1

- Downloads the matching agent binary from the hub's `/dl` (amd64/arm64
  detected from the target CPU).
- Installs the `OpenRelayAgent` service (auto-start, crash restart via
  `sc.exe failure`), adds the inbound firewall rule, starts it.
- **Idempotent**: if the service already exists it exits 0 without
  changes. Safe to re-run at every boot — that is what makes GPO usable.
- Uninstall: `powershell -File install.ps1 -Uninstall` (stops, deletes
  the service and removes `C:\ProgramData\OpenRelay`).

One-liner from any PowerShell on the target (needs network access to the
hub — the same reachability the agent itself requires):

    powershell -NoProfile -ExecutionPolicy Bypass -c "iex (iwr 'http://<server>:<port>/install.ps1' -UseBasicParsing).Content"

### GPO (domain fleet)

Computer Configuration → Windows Settings → Scripts (Startup) →
PowerShell tab → add `install.ps1` (copy it to the netlogon share or any
path reachable at boot). Every machine in the OU installs the agent at
its next boot; already-installed machines no-op in a few milliseconds.

Notes:
- Startup scripts run as SYSTEM — no user interaction, logon not needed.
- The target must reach `http://<server>:<port>/` at boot time; on
  multiple subnets make sure the hub is routable.
- Agents self-update from the hub afterwards; GPO never re-runs the
  installer for updates.

## 3. WinRM (a few machines, admin credentials in hand)

**From the admin UI (ADR-014)**: `+ Add device` → bottom of the dialog →
host, admin user, password → **Deploy**. The hub drives the target with
its own PowerShell remoting client (`New-PSSession` — Negotiate/NTLM,
5985); if the target has WinRM disabled, the hub first enables it
through WMI/DCOM with the same credentials (`Enable-PSRemoting` via
`Invoke-CimMethod`, needs RPC 135 reachable), then installs
`/install.ps1` and verifies the service. The per-step log comes back
with the response; credentials are used for that request only — nothing
is stored, logged, or audited beyond host+user+result. **Deploying from
the hub UI requires a Windows hub** (it runs powershell.exe locally);
Linux hubs report the missing capability in the step log.

Manually, the same thing from any admin workstation:

    $c = Get-Credential                       # target's local/domain admin
    $s = New-PSSession -ComputerName PC-01 -Credential $c
    Invoke-Command -Session $s -ScriptBlock {
      powershell -NoProfile -ExecutionPolicy Bypass -c "iex (iwr 'http://<server>:<port>/install.ps1' -UseBasicParsing).Content"
    }
    Remove-PSSession $s

WinRM prerequisites on the target:
- Domain-joined machines usually have it on already (GPO-deployed
  `Enable-PSRemoting`); workgroup machines need one local action:

      winrm quickconfig            # elevated, on the TARGET

- If the target's network profile is **Public** (typical for home LANs),
  `Enable-PSRemoting -SkipNetworkProfileCheck` plus a profile-scoped
  firewall rule is the minimal variant; `quickconfig` sets the Private
  profile rules and refuses Public by design — that is a feature, not a
  bug: enabling remote admin on a Public profile invites the internet café
  next door. The hub-side bootstrap uses the `-SkipNetworkProfileCheck`
  variant, so its rules stay local-subnet-scoped.
- The WMI bootstrap path needs RPC 135 (+ a dynamic RPC port) reachable
  on the target — open on domain networks and typical home LANs;
  locked-down firewalls that block RPC leave the manual `quickconfig`
  route as the fallback.
- **Workgroup + local account caveat (UAC)**: by default Windows gives
  remote logon sessions of *local* accounts a filtered (non-elevated)
  token, so a bootstrap that succeeded at the WMI level may still fail
  to actually enable WinRM (the enable runs without admin rights,
  silently). Domain accounts are unaffected. To allow local-account
  remote admin on the target, set on it:

      Set-ItemProperty HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System `
        -Name LocalAccountTokenFilterPolicy -Value 1

  (or use a domain account). The deploy step log shows this case as
  `bootstrap ok` followed by `winrm still unreachable` — that is this
  filter talking.

## Assisted hosts

A host installed remotely still runs in `managed` mode (input allowed in
sessions) by default. For machines where a human must stay in charge
(relatives' PCs), install with `-Mode assisted` — the deploy dialog's
Windows tab passes `-mode managed`; edit the generated line, or flip the
mode later from the admin device menu. Assisted hosts ask their console
operator (`-allow-input`) before input/files/terminal work.

## Session targeting (viewing RDP / terminal-server sessions)

By default "View" streams the host's **console** desktop — which is the
locked screen when the operator is connected by RDP. With session
targeting the hello advertises the host's interactive login sessions
(Windows WTS enumeration: who is logged on where), and the web
controller's device list gains a session dropdown: "View" can stream
the RDP session itself or a specific user's desktop on a terminal
server.

Nothing to configure: the service and agent installed by install.ps1
already carry it (server ≥ this release, agent ≥ this release). The
mechanism is runtime plumbing — an explicit-session offer makes the
console agent ask the SYSTEM service to place a capture helper inside
the target session (session user's token, high integrity + UIAccess,
`-capture-worker`), and the helper pumps that desktop's frames through
the console agent. The helper lives exactly as long as the view.

Bounds and behavior to expect:

- The session is fixed at connect time. Display switching inside the
  session works; switching to a different login session means
  reconnect (the picker re-lists live sessions).
- Audio and preview thumbnails stay console-side; the audio button
  reports a clean denial inside a foreign session. Clipboard sync
  technically stays active but exchanges with the CONSOLE session's
  clipboard — treat it as console-only inside a foreign view.
- A session picked in the UI that logged off meanwhile is denied with
  `no-session` — the controller stops retrying and surfaces it.
- Sessions list refreshes on the agent's reconnect to the hub (and the
  device list on a page reload), not live-second-by-second.

Security note: the spawn RPC verifies the caller is the agent binary
(PID → image path) and the handshake pipe is GUID-named with a
SYSTEM+Users SDDL. On single-admin machines and trusts-your-users
terminal servers this is fine; hosts with **mutually distrusted
interactive users are out of scope for v1** — any local user process
could reach the spawn surface (it is local-only and agent-limited, but
not per-user isolated). Keep such servers off session targeting or
wait for the per-user isolation follow-up.

## Hub-side firewall rule

The hub port itself must be reachable from the agents' machines; on a
Windows hub the firewall blocks it by default (the failure looks like
"agent won't connect"). Either run once from an elevated shell —

    openrelay-server -install-firewall -listen :8080

(it adds the inbound TCP rule and exits; idempotent, so GPO/startup
scripts can re-run it) — or press **Firewall rule…** in the admin
panel's device view, which runs the same netsh as the server process.
The rule name carries the port (`OpenRelay Hub TCP 8080`), so a later
listen-address change installs a fresh rule instead of leaving the old
one open. Linux hubs need no rule; a reverse proxy or TLS termination
does not change the inbound port story.

## See also

- docs/HUB.md: hub listeners, TLS/reverse proxy, flags, troubleshooting
- ADR-005: key-authenticated registration (TOFU + per-connection challenge)
- ADR-011: agent self-update via the `/dl` manifest
- ADR-012: controller access tokens (no per-device password)
- docs/RISKS.md: residual risks around deployment and trust
