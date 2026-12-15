# Running the hub

The operational half of docs/DEPLOY.md (which covers installing agents):
listeners and ports, TLS, reverse proxies, flags, and what the logs mean.

For a containerized Linux deployment see
[docs/DOCKER.md](DOCKER.md) — one image, one volume, first-run admin
setup over the web.

## Listeners and ports

One process, up to three listeners:

| Port | Flag | Serves | Firewall |
|---|---|---|---|
| `:8080` (default) | `--listen` | everything: signaling, downloads, admin | open inbound — agents and controllers reach it |
| `:9090` | `--admin-addr` | the admin plane (same UI as on :8080) | keep loopback (`127.0.0.1:9090`) unless the LAN needs it |
| `:80` | `--http-addr` | ACME challenges + redirect (TLS mode only) | open inbound for Let's Encrypt |

What lives on the main listener (ADR-015: nothing answers without a
session or a token — an anonymous browser gets the admin login page):

- `/ws` — agent/controller signaling (WebSocket upgrade, protocol 2)
- `/dl/*` — agent binaries + update manifest (ADR-011)
- `/install.ps1` — the one-liner installer (DEPLOY.md §2)
- `/api/devices`, `/api/controller-auth` — controller API (Bearer token)
- `/stats` — controller-plane stats (Bearer token)
- `/admin/` — the admin UI (TOTP login; also mounted on `--admin-addr`)

## TLS

**Native (recommended):** run with `--domain example.com` and port 80
reachable. The hub serves https/wss itself (autocert, ADR-007), the
install one-liner and the deploy dialog advertise `https://`/`wss://`
correctly, and agents validate the Let's Encrypt chain — no extra
infrastructure.

**Reverse proxy (Nginx Proxy Manager and friends):** supported, with one
honest caveat — the hub sees plain HTTP behind the proxy, so `/install.ps1`
and the deploy dialog still render `ws://`/`http://` links. The proxy must
therefore answer plain http/ws on the same name (publish 80 → 8080 next to
443), or the generated one-liners will not connect. NPM setup:

- Proxy host: your domain → `http://<hub-ip>:8080`
- Enable **Websockets Support** (the `/ws` upgrade is the whole protocol)
- No rewrites, no custom locations; every path goes to the hub as-is
- `:9090` is not exposed through the proxy — it stays a local convenience

Caddy: `example.com { reverse_proxy <hub-ip>:8080 }` — same caveat, same
fix. Note the proxy's rate limits / body size must not clamp `/dl`
(agent downloads are ~12 MB).

## Server flags

    openrelay-server [flags]

| Flag | Default | Meaning |
|---|---|---|
| `--listen` | `:8080` | main listener (`host:port`) |
| `--data` | `./data` | state directory (SQLite store, TLS cache) |
| `--domain` | — | enable TLS via Let's Encrypt for the domain(s); comma-separated |
| `--http-addr` | `:80` (TLS mode) | plain listener for ACME + redirects |
| `--admin-addr` | — | additional admin-plane listener, e.g. `127.0.0.1:9090` |
| `--admin-qr` | off | print the admin TOTP enrollment QR and exit |
| `--config` | — | openrelay.yaml (OR_* env vars also apply) |

The advertised URL for deploys (ADR-014) is `https://<domain>` in TLS
mode, otherwise `http://<primary-LAN-IP>:<port>` — loopback is never
advertised.

## Agent flags

    openrelay-agent --server ws://<hub>:8080/ws --state <dir> [flags]

| Flag | Default | Meaning |
|---|---|---|
| `--server` | — (env `OR_AGENT_SERVER`) | signaling URL |
| `--state` | `./agent-state` | state directory (env `OR_AGENT_STATE`) |
| `--name` | hostname | device name (env `OR_AGENT_NAME`) |
| `--mode` | `assisted` | `managed` (unattended) or `assisted` (console operator confirms) |
| `--allow-input` | off | input control on an *assisted* host (managed always has it) |
| `--fps` | 15 | capture frame rate target |
| `--jpeg-quality` | 70 | JPEG quality (floors adaptively under congestion) |
| `--max-width` | 1920 | downscale frames wider than this (0 = native) |
| `--files` | on | file-transfer channel (lands in `<state>/Transfers`) |
| `--max-transfer-mb` | 2048 | per-file transfer cap, MiB |
| `--term` | `powershell.exe -NoProfile` | terminal shell; `""` disables the channel |
| `--audio` | on | playback loopback channel |
| `--max-session-min` | 0 | hard session cap, minutes (0 = unlimited, ADR-013) |
| `--idle-min` | 0 | end sessions idle this many minutes (0 = off) |
| `--log-file` | `<state>/agent.log` | child/sidecar log target |

Windows service layout (installed by install.ps1 / remote deploy):
`C:\ProgramData\OpenRelay\` holds the service image `openrelay-agent.exe`,
the supervisor sidecar `agent.exe`, and `state\` with `agent.json`
(identity: key + id), `agent.log` (the child), and `service.log` (the
supervisor — see below). Uninstall removes the whole directory.

## Troubleshooting

**Device shows offline right after a deploy.** The deploy's last step
already waits for registration (45 s) and names the device when it comes
online. When it times out: the service is running but the agent is not
reaching the hub. On the target read
`C:\ProgramData\OpenRelay\state\service.log` — every spawn failure is
logged there:

- `child spawned` — the supervisor placed the child in the console
  session (or session 0 with nobody logged on). Registration problems
  are then in `agent.log` (wrong `--server`, TLS errors, hub firewall).
- `sidecar is not runnable; rewriting from the service image` — a
  truncated/corrupt `agent.exe` was detected and replaced; the next
  line shows whether the retry spawned.
- `child spawn failed ...` — CreateProcess itself failed; the error text
  names the cause. Retries continue with backoff up to 30 s — the
  service keeps trying, it does not give up.

**Black screen in the viewer.** The capture WARN lines in `agent.log`:

- `desktop duplication unavailable, using GDI capture` — DXGI fell back
  (RDP session, driver without duplication). GDI works but is slower.
- `desktop duplication keeps failing; GDI capture for a while` — DXGI
  hit repeated errors (mode change, secure desktop); it self-heals and
  returns to DXGI. Transient black frames around a UAC prompt or a
  resolution switch belong here and clear on the next keyframe.

**Sessions drop when the network blinks.** Known gap: the controller
does not yet auto-reconnect (roadmap); reload the page and re-enter —
the host stays connected the whole time.

**Hub restarted.** Devices re-register within seconds of the hub coming
back (the agent retries forever); nothing to do.

**Admin locked out / new authenticator.** Delete the `admin_totp_secret`
row in the store's `meta` table and restart — a fresh secret is
generated and the enrollment QR is printed once to the server log.
