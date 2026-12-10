# OpenRelay

Self-hosted remote desktop for one technical owner: your machines (**managed**)
and your relatives' machines (**assisted**), all through your own server.
No third-party cloud, no telemetry, no accounts.

**Status: M0 — foundation** (repo scaffold, signaling, device store, CI).
Roadmap: M1 view-only path → M2 input control → M3 security hardening →
M4 terminal / files / audio / recording → M5 more host platforms → M6 stretch.

- Docs: [ADRs](docs/adr/), [security model](docs/SECURITY.md),
  [risks](docs/RISKS.md), [Russian README](docs/ru/README.ru.md)
- License: [GPLv3](LICENSE) — no CLA.

## Build (dev)

Requires Go 1.27+ and Node 22+/pnpm.

    go build ./...
    go test ./...
    pnpm --dir web install && pnpm --dir web build   # embeds into internal/webui/dist

## Run (dev smoke test)

    go run ./cmd/server -listen :8080 -data ./data
    go run ./cmd/agent -server ws://localhost:8080/ws -state ./agent-state

Open http://localhost:8080 — status page; `/healthz` and `/stats` are JSON.
The agent connects, registers, and shows up under `connections.hosts`.
Real demo instructions (browser watches a live screen) land with M1.

> ⚠ M0 has no authentication and no TLS by default — LAN-only, never expose
> it to the internet (see [RISKS.md](docs/RISKS.md)).
