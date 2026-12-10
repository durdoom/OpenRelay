# OpenRelay

Self-hosted remote desktop for one technical owner: your machines
(**managed**) and your relatives' machines (**assisted**), all through your
own server. No third-party cloud, no telemetry, no accounts.

**Status: M0 — foundation, complete.** Signaling, device registry, agent
identity, web client, CI, and packaging all work; media (screen view) lands
in M1. Roadmap: M1 view-only path → M2 input control → M3 security hardening
→ M4 terminal / files / audio / recording → M5 more host platforms → M6
stretch.

- Docs: [ADRs](docs/adr/), [security model](docs/SECURITY.md),
  [risks](docs/RISKS.md), [Russian README](docs/ru/README.ru.md)
- License: [GPLv3](LICENSE) — no CLA.

> ⚠ M0 has no authentication and no TLS by default. LAN-only: never expose it
> to the internet (see [RISKS.md](docs/RISKS.md)).

## What works in M0

- Single **server binary** (`cmd/server`): HTTP/WS signaling hub, `/healthz`,
  `/stats`, embedded web client (client and server always the same version),
  SQLite single-file state (WAL).
- **Agent** (`cmd/agent`): persistent Ed25519 device identity (id derived
  from the key), connect → register → serve loop with exponential-backoff
  reconnects.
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

    ./bin/openrelay-agent -server ws://127.0.0.1:8080/ws -state ./agent-state -name my-laptop

### Demo (M0 smoke path)

1. Open **http://127.0.0.1:8080/** — status page (version, uptime, gauges).
2. Check **http://127.0.0.1:8080/stats** — `"hosts": 1` while the agent runs;
   it drops to `0` seconds after you stop the agent (Ctrl+C).
3. Kill the agent mid-run and restart it — it reconnects and the server
   replaces the stale session (ADR-001 rule 2).
4. `./data/openrelay.db` is the whole server state; stop the server and copy
   the file to back everything up.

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
