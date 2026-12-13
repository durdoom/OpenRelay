# ADR-011: Agent auto-update

Date: 2026-12-13. Status: accepted.

## Context

Every agent change meant a manual upgrade dance per host (stop service,
download the binary from the hub's `/dl/`, start service). With one hub
and managed hosts that is exactly the deployment the hub can already
serve itself: `/dl/` hands out the embedded agent binaries, and gen-dist
knows what it built. The missing pieces were stable per-build versioning
and a safe self-replace.

## Decision

**Versioning.** gen-dist stamps every agent binary with the git short
hash (override: `OR_DIST_VERSION`) via `-ldflags -X
openrelay/internal/version.Version=...`, and writes `manifest.json`
next to the artifacts:

```json
{
  "version": "3fa1b2c",
  "files": {
    "openrelay-agent-windows-amd64.exe": { "sha256": "…", "size": 14274560 }
  }
}
```

The server serves it at `/dl/manifest.json` with `Cache-Control:
no-cache`. A fresh checkout without gen-dist artifacts serves 404, and
agents just keep polling.

**Update flow.** The agent polls the manifest — first check 2–5 minutes
after start (jittered; `-update-delay` overrides for tests), then
hourly. A manifest version different from its own triggers:

1. download `openrelay-agent-<goos>-<goarch>[.exe]` into a `.part` file
   **next to the running executable** (same volume, so the swap is a
   rename);
2. verify sha256 **and** size against the manifest; mismatch deletes the
   `.part` and aborts (the old build keeps running);
3. swap: Windows renames the running exe to `.old` (allowed even while
   mapped), moves the `.part` into the free path, removes stale `.old`
   from the previous cycle; unix does an atomic same-dir rename over the
   running binary;
4. `exit(0)` — the service supervisor (Windows, `supervise`) respawns the
   child on the new build; on Linux systemd `Restart=always` and on macOS
   launchd `KeepAlive` do the same.

**Consent to swap.** Exiting is only safe when something restarts us.
On Windows the supervisor passes `-supervised` to its child; without it
(unmanaged manual runs) the agent only logs that an update is available.
On unix the agent always assumes the service manager restarts it — our
systemd unit ships `Restart=always` and the launchd plist `KeepAlive`.

**Trust model.** Manifest and artifact ride the same origin as the
initial deployment download (`/dl/` is unauthenticated by design,
ADR-008). The digest binds artifact to manifest but nothing is signed:
an attacker who can MITM the hub can serve a malicious update. Deploy
the hub behind TLS (`wss`) for anything beyond a trusted LAN. Code-level
mitigations: digest + size check before touching the running binary,
swap that preserves the old build (`.old` / rename-back on failure), and
exit-only-after-verified-swap.

**Session impact.** An update during an active view session drops it
(client sees the stream end; reconnect re-attaches). Polling hourly and
jittered makes collisions rare.

## Consequences

- Fleet convergence: every managed host is on the hub's embedded build
  within an hour of a server upgrade, no per-host commands.
- `version` in the agent's startup log and `-version` output becomes
  meaningful (commit hash instead of `dist`).
- Rollback = rebuild the server from the older commit: its manifest
  version propagates to agents on their next poll.
- The supervisor, systemd and launchd restart paths are the trusted
  "someone brings us back" requirement; a bare `./agent` run on Windows
  will not self-replace.
