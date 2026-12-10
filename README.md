# OpenRelay

Self-hosted remote desktop for one technical owner: your machines
(**managed**) and your relatives' machines (**assisted**), all through your
own server. No third-party cloud, no telemetry, no accounts.

**Status: M3a — hardened access, works.** Screen streaming over WebRTC
(encrypted end to end) plus mouse/keyboard injection on Windows hosts,
gated by **argon2id device passwords** and **key-authenticated device
registration** (ADR-004 consent rules, ADR-005). Roadmap: M3b TLS
autocert + rate limiting → M3c admin plane (TOTP, audit log) → M4
terminal / files / audio / recording → M5 more host platforms → M6
stretch → M7 Android host agent ([ADR-006](docs/adr/ADR-006-m7-android.md)).

- Docs: [ADRs](docs/adr/), [security model](docs/SECURITY.md),
  [risks](docs/RISKS.md), [Russian README](docs/ru/README.ru.md)
- License: [GPLv3](LICENSE) — no CLA.

> ⚠ M0 has no authentication and no TLS by default. LAN-only: never expose it
> to the internet (see [RISKS.md](docs/RISKS.md)).

## What works

- Single **server binary** (`cmd/server`): HTTP/WS signaling hub, `/healthz`,
  `/stats`, `/api/devices`, embedded web client (client and server always the
  same version), SQLite single-file state (WAL).
- **Agent** (`cmd/agent`): persistent Ed25519 device identity (id derived
  from the key), connect → register → serve loop with exponential-backoff
  reconnects.
- **View-only remote desktop (M1)**: agent captures the screen (pure Go,
  CGO-free), streams chunked JPEG frames over a DTLS-encrypted WebRTC
  DataChannel; the web controller shows it live on a canvas. Sessions are
  gated by a **pairing PIN** (printed by the agent, constant-time checked,
  replaced per session — see [ADR-003](docs/adr/ADR-003-m1-media.md); proper
  argon2id passwords land in M3).
- **Input control (M2)**: the controller's mouse and keyboard reach the
  host via `user32!SendInput` (pure Go, no CGO). Events are text frames on
  the same DataChannel ([ADR-004](docs/adr/ADR-004-m2-input.md)). The
  **Control** toggle in the web UI is opt-in per session and shows a red
  CONTROL badge while active. Authorization is host-side:
  **managed** hosts accept input for PIN-valid sessions; **assisted** hosts
  require the operator's explicit `-allow-input` consent flag. Enablement
  and event counts are audit-logged on the host.
- **Hardened access (M3a)**: the pairing PIN is gone. Each host has a
  **device password** verified with **argon2id** — the hash lives only in
  the host's state dir, offers carry the plaintext through the opaque
  relay ([ADR-005](docs/adr/ADR-005-m3a-passwords-keys.md)). Devices
  **register their Ed25519 key on first connect** (TOFU, audited) and
  **sign a per-connection challenge** on every later connect — a stolen
  device id alone is worthless. `-pin` remains a deprecated alias.
- **Signaling protocol v1** (ADR-001): JSON envelopes over WebSocket,
  `hello/welcome/offer/answer/ice/bye/ctrl/error`, opaque relay of SDP/ICE,
  reconnect-replaces-session semantics.
- **Ops**: structured JSON logs with optional rotation, aggregate-only
  `/stats`, `docker compose up` dev deployment, goreleaser/cross-compile
  packaging, GitHub Actions CI.

## Quick start (dev)

Requires Go 1.27+ (web client is pre-built and vendored; Node/pnpm needed
only for UI changes).

    go build -o bin/openrelay-server ./cmd/server
    go build -o bin/openrelay-agent ./cmd/agent

    ./bin/openrelay-server -listen 127.0.0.1:8080 -data ./data

Second terminal — a host agent:

    ./bin/openrelay-agent -server ws://127.0.0.1:8080/ws -state ./agent-state -name my-laptop -mode managed

Note the **device password** in the agent log (generated once, stored in
`agent-state/password.json`; set your own with `-password`).

### Demo (view and control a real screen)

1. Start the server and the agent as above.
2. Open **http://127.0.0.1:8080/** — the device list shows `my-laptop`
   (online dot, mode). Press **View**, enter the **device password**, and
   the host's live screen starts streaming to the canvas.
3. **View-only is the default**: nothing you click reaches the host until
   you press **Control: off**. While control is on, a red **CONTROL** badge
   is shown, your clicks/keys go to the host (the agent logs
   `INPUT CONTROL ENABLED` and per-session event counts). Press the toggle
   again to drop back to view-only.
4. On an **assisted** host (the default mode), input stays denied until the
   operator at the console starts the agent with `-allow-input`.
5. **Disconnect** ends the session (`bye` → the agent stops capturing).
6. Check **http://127.0.0.1:8080/stats** — gauges for hosts/controllers and
   relayed signaling messages.
7. Kill the agent mid-run and restart it — it reconnects, **signs the
   server's challenge with its device key**, and the server replaces the
   stale session (ADR-001 rule 2). Watch the logs: `device authenticated`.
8. `./data/openrelay.db` is the whole server state; stop the server and copy
   the file to back everything up.

Agent flags worth knowing: `-password` (device password; default:
generated once and stored in `<state>/password.json`), `-fps` (default
15), `-jpeg-quality` (default 70), `-mode` (`managed`|`assisted`, default
assisted), `-allow-input` (enable input control on an assisted host — the
operator's explicit consent), `-pin` (deprecated alias for `-password`).

> ⚠ Transport security (TLS) and rate limiting arrive in M3b; run LAN-only
> until then (see [RISKS.md](docs/RISKS.md)).

### Docker compose (dev)

    docker compose up -d --build
    curl http://localhost:8080/healthz   # {"status":"ok"}

## Configuration

Server: one optional YAML file (`-config openrelay.yaml`), overridden by
`OR_*` environment variables (file < env < flags).

| Key | Env | Default | Meaning |
| --- | --- | --- | --- |
| `listen_addr` | `OR_LISTEN_ADDR` | `:8080` | main HTTP/WS listener |
| `data_dir` | `OR_DATA_DIR` | `./data` | SQLite state directory |
| `log_level` | `OR_LOG_LEVEL` | `info` | debug/info/warn/error |
| `log_file` | `OR_LOG_FILE` | *(stderr)* | additionally log rotated JSON here |

Agent flags: `-server` (required), `-state`, `-name`, `-log-level`;
env twins `OR_AGENT_SERVER`, `OR_AGENT_STATE`, `OR_AGENT_NAME`.

## Development

    go test ./...          # unit + integration (in-process, headless)
    go vet ./...
    golangci-lint run      # same linters CI enforces
    pnpm --dir web install && pnpm --dir web build   # rebuild + re-vendor UI

The built client is **vendored into git** (`internal/webui/dist`) so a plain
`go build` embeds the real UI without a Node toolchain; CI fails when the
vendored copy is stale. Cross-compile matrix: linux/amd64, linux/arm64,
windows/amd64, windows/arm64, darwin/amd64, darwin/arm64 (CGO_ENABLED=0).

## Layout

    cmd/server, cmd/agent    — binaries
    internal/                — config, logging, metrics, store, signaling, httpapi, webui
    agent/                   — identity, client (agent-only packages)
    web/                     — Preact controller source
    docs/                    — ADRs, security, risks, ru docs

## Hard requirements tracking

The ten non-negotiables (certs, single binary, trust model, encryption,
updates, admin UI, ops, deploy, license, monitoring policy) are tracked
milestone by milestone; see [ADR-002](docs/adr/ADR-002-security-model.md) for
the trust model and [docs/SECURITY.md](docs/SECURITY.md) for the per-milestone
STRIDE-lite review.
