# ADR-014: Remote deploy — agent installation over WinRM from the admin UI

Date: 2026-12-14
Status: accepted

## Context

The fleet-install path (commit f6e3f8f) made installation a copy-paste
job: `/install.ps1` as a GPO startup script, a WinRM one-liner, or a
local run. The remaining friction is physical: somebody must execute
the command ON the target, which means RDP, Quick Assist, or a walk
across the room — exactly the chores a remote-desktop tool exists to
remove. The operator already holds the strongest credential in the
environment (the local/domain admin); the hub already serves the
binaries; the installer is idempotent. What is missing is the last
hop: running the installer on the target from the admin UI.

One blocker remains for non-domain machines: WinRM is disabled by
default there. Ironically, Windows ships a second remote-execution
channel that is on whenever admin shares work: WMI over DCOM
(RPC 135 + a dynamic port) — `Invoke-CimMethod Win32_Process.Create`
with admin credentials runs any command, including
`Enable-PSRemoting -Force`, which turns WinRM on for the deploy that
follows.

## Decision

1. The admin plane gains `POST /admin/api/deploy {host, user, pass}`:
   the hub connects to the target **through its own Windows PowerShell
   client** (`New-PSSession`/`Invoke-Command` over WinRM — Windows'
   battle-tested Negotiate/NTLM/Kerberos, no third-party auth code in
   the trust path) and runs the **same idempotent `/install.ps1`** the
   hub serves, executed base64-wrapped inside the script block (no
   quoting layer can mangle it). Steps: probe → install → verify
   (service Running) → **device online** (amended 2026-12-14: the hub
   polls its own registry until the deployed agent registers, 45 s
   budget; a device already online whose name matches the target counts
   immediately — redeploy. A service that runs but never registers is
   now a failed deploy, not a green one — that silence once masked a
   supervisor bug). The response carries the per-step log. A pure-Go
   WinRM client was evaluated first and rejected: against current
   Windows builds its NTLM exchange was rejected with 401 while the
   OS's own client worked — keeping third-party auth code out of the
   loop is worth the Windows-hub requirement (which the bootstrap
   already had).
2. When WinRM is unreachable, the hub **bootstraps it through WMI**:
   a local PowerShell on the hub (`Invoke-CimMethod` with the entered
   credentials) creates a process on the target that runs
   `Enable-PSRemoting -Force -SkipNetworkProfileCheck`, then the
   deployer polls WinRM (5 tries) and proceeds. This needs a Windows
   hub (it shells out to `powershell.exe`); the WinRM path itself is
   cross-platform.
3. The install script's URLs are baked from an **advertised hub URL**
   computed at startup: `-domain` (https) or the primary LAN IP + main
   port (netinfo). Never a loopback address — the admin plane's own
   request host is irrelevant to the target.
4. The operator's credentials are **transient**: they exist inside the
   one request, are never stored, never logged, and the audit row
   (`device.deploy`) records host + user + result only. Deploying
   requires the admin TOTP session, like every admin action.
5. Targets download the agent binary from the hub's `/dl` themselves —
   the same reachability the agent needs afterward anyway; no binary
   push through WinRM.

## Consequences

- **Deploy is a Windows-hub feature end to end** (the runner and the
  bootstrap both shell out to powershell.exe); Linux hubs build, run,
  and serve everything else, and the endpoint reports the missing
  capability in the step log instead of failing obscurely.

- The hub becomes a **pivot**: whoever holds the admin TOTP can aim
  domain-admin credentials at arbitrary hosts. This is the accepted
  trust model (ADR-002/ADR-012: the hub is the same trust anchor that
  already mints view tokens); the STRIDE review in SECURITY.md spells
  it out.
- NTLM over HTTP on the LAN: the password never crosses as plaintext
  (NTLM exchange), but the NTLM hash is exposed to the target —
  standard Windows remote-admin semantics, unchanged from doing the
  same via `Enter-PSSession` from a workstation.
- Workgroup targets still need a **local** admin account; domain
  targets accept domain credentials. Machines with Public network
  profile get `SkipNetworkProfileCheck` (local-subnet-scoped rules) —
  deliberately narrower than forcing all profiles open.
- The deploy is synchronous and bounded (10-minute command timeout);
  the admin UI streams nothing until it finishes. Fine for a
  single-operator plane; a job queue would be over-engineering.
- Failed bootstraps are the expected case on locked-down networks
  (RPC 135 filtered) — the step log says so, and the manual WinRM
  prerequisite in docs/DEPLOY.md remains the fallback.
