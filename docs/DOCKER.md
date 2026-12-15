# Deploying the hub with Docker (Linux)

The hub ships as a single container: the server binary with the agent
installers for six platforms embedded. All state lives in one volume —
back that up and you can rebuild the container freely.

## Quickstart

```sh
docker compose up -d --build
```

Then open **`http://<host>:8080/admin/`** and complete the first-run
setup (below). That is the whole deployment.

## First run: create the admin account

A fresh data directory has no admin — the hub starts in **setup mode**
and the web UI at `/admin/` walks you through:

1. **Create the account** — admin login and a password (8+ characters).
2. **Enroll your authenticator** — scan the QR with any TOTP app
   (Aegis, 1Password, Google Authenticator, …).
3. **Confirm** — enter the 6-digit code from the app. The admin is live
   and you are signed in.

> **Do this immediately after the container comes up.** Until the setup
> completes, anyone who can reach the port can open `/admin/` and create
> the admin account instead of you (the wizard runs exactly once — after
> the account exists the setup endpoints are closed for good). On a
> public server, bring the container up behind a firewall or tunnel and
> finish the setup before exposing the port.

Devices registered before the setup completes keep waiting in the
device registry; nothing is lost by setting up first.

## What listens where

| Port | Purpose |
|------|---------|
| 8080 | Everything an operator or an agent needs: web UI, `/ws` signaling, `/admin/`, agent downloads (`/dl/`) |
| 9090 | Optional dedicated admin listener (`--admin-addr`) |

The admin plane also lives under the main listener (`/admin/`), so a
single published port is enough. Mount `9090` only if you want the
admin plane on a separate interface (e.g. loopback-only via
`ports: - "127.0.0.1:9090:9090"`).

## Connecting devices

Install the agent on each machine you want to reach, pointing it at the
hub:

```sh
openrelay-agent --server ws://<host>:8080/ws --mode managed
```

The **+ Add device** dialog in the admin UI generates the exact command
(`.ps1` one-liner for Windows, `.sh` for Linux/macOS) — copy it to the
target host. Managed agents register on first connect and appear in the
device list; the access key is minted from the admin session.

## TLS

The container serves plain HTTP on 8080. Two ways to add TLS:

- **Built-in ACME (autotls)**: run the hub with a public hostname and
  the TLS flags (see the hub README) — it obtains a certificate itself;
  login and session cookies then carry the `Secure` flag automatically
  (the server marks them secure for TLS connections). In compose, pass
  the domain via environment (`OR_DOMAIN`) and mount port 443.
- **Reverse proxy** (Caddy, Traefik, NGINX): terminate TLS in front and
  proxy to `8080`. WebSocket upgrade for `/ws` must be forwarded (all
  three do this by default). Note the admin cookie's `Secure` flag is
  set by the Go server, so behind a terminating proxy it is absent —
  the cookie is still scoped (`Path=/admin`, `HttpOnly`,
  `SameSite=Strict`) and never leaves the proxied origin.

## Data and backups

Everything persistent lives in the `openrelay-data` volume mounted at
`/home/nonroot/data`: the SQLite store (devices, sessions, audit, admin
account), device keys, and the legacy meta state. Back it up:

```sh
docker run --rm -v openrelay-data:/data -v "$PWD:/backup" alpine \
  tar czf /backup/openrelay-data.tar.gz -C /data .
```

Bind mounts work too (`-v /srv/openrelay:/home/nonroot/data`); the
container runs as UID 65532 (distroless nonroot), so
`chown 65532:65532` the host directory first.

## Building details

- Multi-stage `golang:1.27-alpine` (digest-pinned) →
  `distroless/static-debian12:nonroot`; `CGO_ENABLED=0` — the store is
  pure-Go SQLite, the binary is fully static.
- `cmd/gen-dist` runs inside the builder and embeds agent binaries for
  windows/linux/darwin (amd64/arm64) into the image; `/dl/` serves them.
- Pass `VERSION=<tag>` to stamp a version string into the build:
  `docker build --build-arg VERSION=v0.1.0 .` (compose reads the
  `OPENRELAY_VERSION` env var).
- The image runs as non-root (UID 65532) with
  `/home/nonroot/data` as its only writable path, and compose adds
  `no-new-privileges`.

## Upgrading

```sh
git pull
docker compose up -d --build
```

State survives in the volume. Data directories created by older
versions (before admin accounts existed) keep working: the hub detects
the legacy TOTP secret and the old code-only login keeps functioning —
the setup wizard is offered only to fresh deployments.
