# ADR-007: M3b — TLS via Let's Encrypt autocert and rate limits

Date: 2026-12-10
Status: accepted

## Context

M3a closed device spoofing and PIN guessing, but the server still speaks
plain HTTP/WS: signaling envelopes (offers, answers, **device passwords**
in offers since M3a) cross the LAN in the clear, and an attacker can flood
the signaling endpoint or the agent's offer handling (each offer costs an
argon2id verification, ~100 ms of CPU) without any bound. M3b is the
transport-hardening increment: real TLS for everyone, cheap rate limits
for the flood paths.

Deployment reality: a self-hosted single owner runs this either LAN-only
or on a tiny VPS with one domain name. Let's Encrypt's HTTP-01 challenge
via autocert gives zero-touch certificates for exactly that shape — no
manual certs, no ACME client scripts (the original spec requires "TLS
autocert LE, no manual certificates").

## Decision

### 1. TLS autocert (opt-in via `domain`)

- New config keys (file < env < flags, like everything else):
  - `domain` (`OR_DOMAIN`) — when **empty (default)** the server behaves
    exactly as before: plain HTTP on `listen_addr`. This keeps every
    existing LAN deployment and the dev demos byte-identical.
  - `http_addr` (`OR_HTTP_ADDR`, default `:80`) — a second listener used
    in TLS mode only: ACME HTTP-01 challenge answers plus redirect of
    everything else to `https://<domain>…`.
  - `acme_cache_dir` (`OR_ACME_CACHE_DIR`, default `<data_dir>/acme`) —
    autocert's certificate cache; backup-friendly (inside the state dir).
- TLS mode (`domain` set): the main listener serves TLS via
  `autocert.Manager` (`Prompt: AcceptTOS`, `HostPolicy:
  HostWhitelist(domain)`, `DirCache`), `ListenAndServeTLS("","")` —
  certificates are fetched and renewed automatically on first handshake.
  **Port convenience:** if `domain` is set and `listen_addr` is still the
  built-in default `:8080`, the server switches it to `:443` and logs the
  switch (a home operator setting just `domain` gets a working HTTPS
  setup; explicit `listen_addr`/`-listen` overrides are respected).
- Multi-domain is a comma-separated `domain` value → `HostWhitelist`
  accepts the list. Certificates for names not in the list are never
  requested (HostPolicy is the safety net against ACME abuse).
- Agents/controllers address the server as `wss://<domain>/ws`;
  browsers get `wss:` automatically from the page protocol (signal.ts
  already derives the scheme). No protocol change: envelopes are
  transport-agnostic.
- Real issuance requires a public DNS name pointing at the server and
  ports 80/443 reachable — deployment conditions, not code conditions;
  RISKS.md documents that the M3b live verification covers wiring, not a
  real LE issuance (no public domain in the dev environment).

### 2. Rate limits (cheap, in-memory, honest)

- **Server: per-remote-IP limiter in front of `/ws`** (the expensive
  entry point: every WS upgrade spawns a goroutine + hello timeout).
  Token bucket, default 30 requests/min sustained, burst 20; over-bucket
  requests get an immediate `429` with `Retry-After`, counted in a
  metric (`ws_rate_limited`). Keys are the **socket** remote address
  (`net.SplitHostPort` of `RemoteAddr`, no `X-Forwarded-For` — header
  spoofing would defeat the limit; reverse-proxy deployments should
  terminate the proxy per ADR-002 and accept per-IP granularity at the
  proxy). Idle buckets are pruned (hourly sweep, 1 h idle TTL) so the
  map cannot grow forever.
- **Agent: per-controller offer budget** (ADR-005 flagged argon2id-per-
  offer as the CPU flood vector). Each controller id gets a token bucket
  (default 6 offers/min, burst 6); over-budget offers are denied with
  `ctrl: session-denied / rate-limited` **before** any hashing and
  counted in the session-close audit (`offers_rate_limited`). Legit
  single-operator use cannot hit this (retries after a typo are ~1/min).
- Both limiters take a `now func() time.Time` for tests; parameters ride
  config (`ws_rate_per_min`, `ws_rate_burst`) with conservative defaults;
  zero/negative disables the respective limiter (explicit opt-out, logged
  at startup).
- No distributed limits, no sliding-window logs — the deployment is one
  server, one owner; a mutex-guarded map of buckets is the whole
  machinery. Complexity budget is spent on M3c instead.

### 3. What does NOT change

- Plain-HTTP mode remains the default and is fully supported (LAN-only
  deployments per RISKS.md); TLS mode is strictly additive.
- The signaling protocol, hub, device keys, and passwords are untouched
  (this ADR is transport + flood control only).
- Admin-plane auth (TOTP) is M3c; the login endpoint will reuse the same
  IP limiter with tighter numbers.

## Consequences

- Passwords and offers stop crossing the wire in cleartext wherever the
  owner can point a domain; LAN-only users keep working unchanged.
- A hostile LAN peer can no longer buy agent CPU with offer floods
  (~100 ms each) or exhaust the server with connection storms beyond the
  burst bucket.
- New operational dependency in TLS mode: ports 80+443 reachable and the
  domain's DNS pointing at the server; cert renewal is automatic but the
  cache dir is state (include it in backups).
- M3c can hang admin login rate limiting on the same limiter type with
  different parameters — no new machinery.

## Verification

- Unit: limiter allow/deny/refill semantics (fake clock), router 429
  under flood, autotls manager wiring (HostPolicy rejects foreign hosts,
  HTTPHandler present), config defaults/parse/validate for the new keys.
- Live (this repo): plain-HTTP regression (`/healthz`, WS session, M3a
  browser e2e unchanged with no `domain`); TLS-mode boot with a placeholder
  domain → HTTP listener answers challenge paths and redirects `/` to
  `https://…`, main listener serves TLS handshake attempts without
  crashing (no cert exists for a fake domain — the failure mode is
  per-connection, the server keeps running).
- Agent offer budget: 8 rapid offers from one controller id → 6 accepted
  (bad-password denials count against the budget — deliberate), 2
  `rate-limited` replies, audit line shows `offers_rate_limited=2`.
