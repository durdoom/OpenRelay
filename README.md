# OpenRelay

Self-hosted remote desktop for one technical owner: your machines
(**managed**) and your relatives' machines (**assisted**), all through your
own server. No third-party cloud, no telemetry, no accounts.

**Status: M5-era — session audit + controller access via admin tokens, works.**
Screen streaming over WebRTC (encrypted end to end) plus mouse/keyboard
injection on Windows hosts, gated by **key-authenticated device
registration** (ADR-004 consent rules, ADR-005); controllers need a
**hub-issued access token minted by the admin TOTP secret** (ADR-012) —
no per-device password. The server speaks HTTPS via automatic Let's
Encrypt certificates when a domain is configured (ADR-007) and ships an
opt-in admin plane with TOTP login, device management, and a durable
audit log (ADR-008).
Roadmap: M4 terminal / files / audio / recording → M5 more host platforms →
M6 stretch → M7 Android host agent ([ADR-006](docs/adr/ADR-006-m7-android.md)).

- Docs: [ADRs](docs/adr/), [security model](docs/SECURITY.md),
  [risks](docs/RISKS.md), [Russian README](docs/ru/README.ru.md)
- License: [GPLv3](LICENSE) — no CLA.

> ⚠ Without `-domain` the server is plain HTTP by design: LAN-only, never
> expose it to the internet (see [RISKS.md](docs/RISKS.md)).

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
- **Hardened access (M3a → ADR-012)**: devices **register their Ed25519
  key on first connect** (TOFU, audited) and **sign a per-connection
  challenge** on every later connect — a stolen device id alone is
  worthless. View access used to require a per-device argon2id
  password; it was removed by owner decision (ADR-012): controllers
  now authenticate with a **30-day token** minted by the admin TOTP
  secret, and the hub rejects tokenless controller hellos before
  registration.
- **File transfer (M4a)**: a **Files** panel in the web controller uploads
  and downloads through the host's dedicated `Transfers` directory
  ([ADR-009](docs/adr/ADR-009-m4-services.md)). sha256 is verified on
  every transfer, names are sanitized, existing files are never
  overwritten (uniquified), a per-file size cap applies, and everything is
  control-gated like input — view-only sessions cannot move files.
  Transfers are counted in the host's session audit log.
- **Terminal (M4b)**: an opt-in **Terminal** panel opens a real shell on
  the host (Windows ConPTY, default `powershell.exe -NoProfile`) rendered
  with xterm.js ([ADR-009](docs/adr/ADR-009-m4-services.md)). Resize is
  propagated to the pseudoconsole, keystrokes are buffered until the
  channel and shell are up, and the shell lives exactly as long as the
  session — closing the view kills it. Control-gated like input; starts
  are audit-logged (`term_sessions`).
- **Audio (M4c)**: a **Start audio** button in the web controller mirrors
  the host's playback in real time — WASAPI loopback of the default
  render endpoint, streamed as raw 48 kHz mono s16le frames (~20 ms) and
  played through an AudioWorklet
  ([ADR-009](docs/adr/ADR-009-m4-services.md)). Session-grade consent:
  starting the view session is the grant, every capture start is loudly
  audit-logged (`audio_sessions` + a host-side warning), and the
  operator's button doubles as the browser-mandated gesture. Congested
  links drop whole frames instead of delaying them. `-audio=false`
  turns the channel off; non-Windows hosts answer unsupported.
- **Session recording (M4d)**: a **REC** button records the view —
  projection canvas plus the audio track — entirely in the browser
  (MediaRecorder, .webm download on stop or disconnect; a red badge
  marks an active recording). The host cannot detect it.
- **Multi-monitor**: the offer names the display to capture and the
  answer lists the host's monitors; the web controller renders one chip
  per display in the toolbar (hidden for single-display hosts) and
  switches mid-session without redialing — the host swaps the capture
  source, invalidates the encoder (full keyframe next frame) and
  confirms with a "display" event. Mouse input travels as fractions of
  the shown display and is remapped into the host's virtual-desktop
  injection space; the agent declares per-monitor DPI awareness so
  enumeration, cursor and capture share physical pixels on scaled
  Windows rigs, with a strict DXGI match guarding the fast path and
  GDI fallback otherwise.
- **Device-list previews**: the admin panel's device rows show a live
  thumbnail (a 240 px q40 JPEG the agent captures on request, one
  in-flight request per device), polled only while the list is open and
  the tab is visible. Per-device toggle in the row menu; the agent's
  `-previews` flag is the hard kill switch.
- **Session targeting** (Windows): the hello advertises the host's
  interactive login sessions and the controller's device list renders
  a session picker — "View" can stream an RDP session while the
  console sits locked, or a specific user's desktop on a terminal
  server. An offer with a session id makes the agent place a capture
  helper inside that login session (spawned by the service with the
  session user's token, high integrity + UIAccess) and pump its
  frames through the console agent. v1 bounds: the session is fixed
  at connect time, audio and previews stay console-side; hosts with
  mutually distrusted local users are out of scope (see DEPLOY.md).
- **Firewall rule installer**: one command opens the hub port in the
  Windows Firewall — `openrelay-server -install-firewall` (elevated,
  idempotent, scriptable from GPO/WinRM) or the admin panel's
  "Firewall rule…" button. The rule name carries the port, so a later
  listen-address change replaces it cleanly.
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

No per-device password: the first View press asks for the **admin TOTP
code** (the same secret as the admin plane) and stores a 30-day token
in the browser (ADR-012).

> **Firewall note:** the first run of each binary makes Windows ask
> whether to allow incoming connections (the server listens on its
> port; the agent only makes outbound connections). For `127.0.0.1`
> testing either answer is fine — loopback is never filtered. For LAN
> use, allow the server binary on private networks.

### Demo (view and control a real screen)

1. Start the server and the agent as above.
2. Open **http://127.0.0.1:8080/** — the device list shows `my-laptop`
   (online dot, mode). Press **View**, enter the **admin TOTP code**
   once (the token lasts 30 days in that browser), and the host's live
   screen starts streaming to the canvas.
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

Agent flags worth knowing: `-log-file`
(mirror logs to a file; defaults to `<state>/agent.log` when running as
a Windows service, where stderr is invisible), `-fps` (default
15), `-jpeg-quality` (default 70), `-mode` (`managed`|`assisted`, default
assisted), `-allow-input` (enable input control on an assisted host — the
operator's explicit consent),
`-files` (serve the file-transfer channel, default on; uploads/downloads
live in `<state>/Transfers`), `-max-transfer-mb` (per-file cap, default
2048), `-term` (shell command line for the terminal channel, default
`powershell.exe -NoProfile`; pass `""` to disable the terminal),
`-audio` (serve the or-audio playback loopback, default on; `-audio=false`
disables it — the channel is WASAPI/Windows-only), `-max-session-min` /
`-idle-min` (session lifetime limits, ADR-013: hard cap on every session
and an idle cutoff with no controller input/actions; 0 = off).

Under Windows the deployed service is a supervisor: session 0 has no
desktop, so the service keeps a child agent process running in the
active console session (RustDesk-style), where view/input/audio see the
real screen; with nobody logged on the child runs in session 0 and only
files/terminal stay available. Logs: `<state>/agent.log` (child) and
`<state>/service.log` (supervisor).

### Deploying agents from the server (one line)

The server build embeds matching agent binaries (CI, release and Docker
builds run `go run ./cmd/gen-dist` first) and serves them at `/dl`:

    curl http://<server>:8080/dl                       # JSON index
    curl -O http://<server>:8080/dl/openrelay-agent-windows-amd64.exe

The admin UI turns this into a **Wazuh-style deploy dialog**: admin →
`+ Add device` → pick Windows/Linux/macOS and arch → copy one command.
It downloads the agent, installs it as a service (`New-Service`,
systemd unit, or launchd daemon) and starts it. The agent registers
under its own **hostname** (TOFU); rename or switch mode later from the
device menu. View access is the admin TOTP token — nothing to
pre-configure on the device.

For fleets: the hub also serves a single idempotent Windows installer at
`/install.ps1` — usable as a **GPO startup script**, a WinRM remote
command, or a plain local one-liner (see
[docs/DEPLOY.md](docs/DEPLOY.md)).

### HTTPS in one line (M3b)

Point a DNS name at the server and give it ports 80/443 — certificates are
issued and renewed automatically (ADR-007):

    ./bin/openrelay-server -domain relay.example.com -data ./data

The main listener switches to `:443` (override with `-listen`); a second
listener on `:80` (`-http-addr`) answers ACME challenges and redirects
everything else to https. Browsers then use `wss://` automatically, and
signaling — including the TOTP code exchange and tokens — stops crossing
the wire in cleartext. Without `-domain` nothing changes (plain HTTP,
LAN-only).

### Docker

Production-style deployment on a Linux host — one container, one volume,
one port, first-run admin setup over the web:

    docker compose up -d --build
    # open http://<host>:8080/admin/ and create the admin account

See [docs/DOCKER.md](docs/DOCKER.md) for the walkthrough (setup wizard,
TLS options, backups, upgrades). For a quick dev smoke the same compose
file works as-is:

    docker compose up -d --build
    curl http://localhost:8080/healthz   # {"status":"ok"}

## Configuration

Server: one optional YAML file (`-config openrelay.yaml`), overridden by
`OR_*` environment variables (file < env < flags).

| Key | Env | Default | Meaning |
| --- | --- | --- | --- |
| `listen_addr` | `OR_LISTEN_ADDR` | `:8080` | main HTTP/WS listener (`:443` in TLS mode by default) |
| `data_dir` | `OR_DATA_DIR` | `./data` | SQLite state directory |
| `log_level` | `OR_LOG_LEVEL` | `info` | debug/info/warn/error |
| `log_file` | `OR_LOG_FILE` | *(stderr)* | additionally log rotated JSON here |
| `domain` | `OR_DOMAIN` | *(off)* | enable TLS mode via Let's Encrypt (comma-separated names) |
| `http_addr` | `OR_HTTP_ADDR` | `:80` | ACME challenge + redirect listener (TLS mode) |
| `acme_cache_dir` | `OR_ACME_CACHE_DIR` | `<data_dir>/acme` | certificate cache (back this up) |
| `ws_rate_per_min` | `OR_WS_RATE_PER_MIN` | `30` | /ws attempts per remote IP per minute (0 disables) |
| `ws_rate_burst` | `OR_WS_RATE_BURST` | `20` | token-bucket burst depth for /ws |
| `admin_addr` | `OR_ADMIN_ADDR` | *(off)* | admin plane listener, e.g. `127.0.0.1:9090` (ADR-008) |

Agents are additionally rate-limited host-side: a controller may start at
most 6 sessions per minute (burst 6) before offers are refused with
`rate-limited` — that keeps argon2id verification from being turned into a
CPU amplifier (ADR-007).

### Admin plane (M3c)

The panel lives at `/admin/` **on the main listener** — same host:port as
the controller, so one URL serves both. The gate follows the data
directory's state:

- **Fresh deployment** → a first-run **web setup wizard**: open
  `/admin/`, choose the admin login and password (8+ characters), scan
  the QR with any authenticator app (RFC 6238), confirm with a first
  code. The wizard runs exactly once — finish it right after the first
  start (until it completes, whoever reaches `/admin/` first creates the
  admin). Do it before exposing the port and before registering devices.
- **Data dirs from older versions** keep the code-only login: the
  legacy TOTP secret still works unchanged (`-admin-qr` re-prints its
  QR sheet).

The login form has a pre-checked "remember this browser for 30 days"
box — tick it and you type login, password and one 6-digit code once a
month.

From the panel you can inspect devices with their key fingerprints and
live online flags, rename devices or flip their mode, reset a device key
(the compromised-key recovery path: the next connect re-runs first-use
registration), **kick** a device (drops its live signaling connection;
the agent reconnects transparently), **delete** a device (full
revocation: trust is gone, the device re-registers from scratch), and
read/filter the audit log (logins, device changes — stored in SQLite,
survives restarts). The JSON API lives under `/admin/api/` for scripting.

For extra isolation the same panel can be bound to a dedicated listener
with `-admin-addr 127.0.0.1:9090` (loopback recommended) — useful when
the main listener is exposed to the internet and the operator wants the
admin surface firewalled separately.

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
