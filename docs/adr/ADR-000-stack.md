# ADR-000: Technology stack and project layout

- Status: Accepted (2026-12-10, M0)
- Deciders: project lead
- Tags: stack, architecture

## Context

OpenRelay is a self-hosted remote desktop system: one technical owner controls
their own machines (**managed** hosts) and assists non-technical relatives
(**assisted** hosts). All traffic flows through the owner's self-hosted server.
The host agent must run on Windows first (service, session-0, later pre-logon
capture); the controller must run in a browser. Deployment targets are
docker-compose and a native single binary on Linux amd64/arm64 and Windows.
No third-party cloud, no telemetry, no accounts. One engineer owns everything,
so the stack must be boring, proven, and cheap to maintain.

## Decision

### Server and all backend code: Go 1.27, CGO_ENABLED=0

- **WebRTC/ICE/DTLS-SRTP: Pion** (`pion/webrtc`, `pion/turn`, `pion/ice`) —
  the most mature pure-Go RTC stack; matches the CGO-free single-binary goal.
  Pion is introduced in M1; M0 ships signaling only, so M0 depends on nothing
  from Pion.
- **Signaling transport: `gorilla/websocket`** — proven, widely used, minimal
  API. (Rejected `coder/websocket`: good library, but gorilla's API is the
  de-facto reference in Pion examples, so less translation risk for a
  team-of-one.)
- **HTTP router: `go-chi/chi/v5`** — stdlib-compatible, no framework magic,
  per-route middleware.
- **State: `modernc.org/sqlite`** — CGO-free SQLite; single-file state
  (backup = copy one file). (Rejected `mattn/go-sqlite3`: cgo breaks simple
  cross-compilation.) Performance is ample at owner scale (tens of hosts).
- **TLS / Let's Encrypt: `golang.org/x/crypto/acme/autocert`** (lands in M1
  together with the embedded TURN server; tls-alpn-01 on the signaling port).
- **Structured logs: stdlib `log/slog` + `natefinch/lumberjack`** rotation.
- **Config: one YAML file + env overlay (`OR_*`)**; when domain mode lands,
  exactly three mandatory settings (domain, LE contact email, admin password).

### Host agent: Go, same repository

- One language across server/agent shrinks the review surface for a solo
  owner and lets both binaries share the signaling protocol package.
- Screen capture (M1, Windows): DXGI Desktop Duplication in a **separate
  helper process** (CGO allowed there) so the agent and the server stay
  CGO_ENABLED=0 and cross-compilable; pure-Go GDI fallback for the MVP.
  Video encode: hardware first (Media Foundation), software fallback.
- All capture/encode/inject code sits behind mockable interfaces; CI runs a
  fake capturer and never needs a GUI.

### Web controller: TypeScript + Preact + Vite

- **Preact** (not React, not Svelte): React-compatible API keeps the large
  React/WebRTC example ecosystem usable; ~4 KB runtime; first-class TS via
  Vite. **Svelte rejected**: nicer compiler, but smaller ecosystem and a
  second paradigm to maintain alone. **Full React rejected**: larger runtime
  with no benefit for this app.
- Build output is embedded into the server binary via `go:embed`
  (`internal/webui/dist`) so client and server are always the same version.

### Repository layout

    cmd/server, cmd/agent                 — binaries
    internal/{config,logging,metrics,store,signaling,httpapi,webui}
    agent/{identity,client,...}           — agent-only packages
    web/                                  — Preact controller (builds into internal/webui/dist)
    docs/adr/, docs/{SECURITY,RISKS}.md, docs/ru/

The module path is `openrelay` (self-hosted project; renaming later is a
mechanical change if it is ever published under a GitHub organization).

## Consequences

+ One static binary per component; trivial cross-compile matrix
  (linux/amd64, linux/arm64, windows/amd64, darwin for the agent).
+ One language and toolchain; CI stays simple and fast.
− modernc.org/sqlite is slower than cgo SQLite; accepted at owner scale —
  revisit only if measurements (not guesses) show admin-UI latency.
− Pion's API still moves; versions are pinned in `go.mod` and upgraded
  deliberately, never transitively.
− The DXGI helper becomes a second Windows binary to sign and distribute;
  accepted in exchange for CGO_ENABLED=0 everywhere else.

## Roadmap mapping

M0 = scaffold, signaling, store, CI (no Pion). M1 = view-only path (Pion,
embedded TURN, autocert). M2 = input control. M3 = hardening (host-side
passwords, device pairing, admin TOTP, audit). M4 = terminal, files, audio,
recording. M5 = more host platforms (ADR per platform before code). M6 =
stretch (Android controller, CLI, wall). M7 (added 2026-12-10) = Android
host agent app — screen share (view + control) plus no-screen device-admin
actions, per ADR-006; motivated by the core use case of assisting
non-technical relatives with their phones. Developed after M6 per the
milestone order; its ADR precedes any code.
