# ADR-002: Security model, trust boundaries, host modes

- Status: Accepted (2026-12-10; phases M1–M4 implement and harden it)
- Tags: security, trust-model, privacy

## Context

One technical owner runs the server and agents on machines they own
(**managed**) and on machines owned by non-technical relatives (**assisted**).
The server is reachable from the internet; hosts sit behind NATs; controllers
are browsers. Remote desktop means full machine control, so the trust model is
a design constraint, not a feature checklist.

## Decision

### Trust boundaries

- **Server** — administered by the owner. It knows the device registry and
  relays signaling. It **never** sees host access passwords (verified on the
  host with argon2id; the hash never leaves the machine) and never holds
  host trusted-device lists (stored on the host). Compromising the server
  yields metadata (ids, names, session lifecycles), not credentials.
- **Host agent** — the enforcement point. It verifies controller
  credentials locally, applies per-host policy (mode, monitoring features),
  and can always refuse or terminate a session locally.
- **Controller** — authenticates with an Ed25519 device keypair; a host
  trusts a controller only after pairing via a short code displayed on the
  host itself (M3).
- **Admin** — separate port bindable to LAN/localhost, TOTP 2FA, full audit
  log (M3). A server admin has no implicit access to any host.

### Invariants (checked against every PR)

1. **No plaintext mode.** TLS for HTTP/WSS (autocert from M1; explicit
   self-signed IP mode for LAN-only), DTLS-SRTP for media and data channels
   via Pion. Hand-rolled crypto is forbidden; only proven libraries.
2. **Host passwords never leave the host**, are never logged, and are never
   stored server-side.
3. **Assisted hosts:** explicit local consent before input control, a
   persistent session indicator while any session is active, and never:
   logging the local user's keystrokes, hooking their terminals/apps, or
   hiding a session. Covert monitoring of an assisted host's user is out of
   scope and MUST NOT be implemented, merged, or advertised — such features
   are capped to managed hosts by construction, not by config toggles.
4. **Managed-host extras** (unattended view, session recording, local process
   telemetry) are per-host config stored server-side and **enforced by the
   agent**, so a leaked admin token alone cannot enable them.
5. **Audit trail** (server-side) always records session start/stop with actor
   and duration; managed hosts additionally audit remote shells per command
   (M4).
6. **Host auto-update is hub-only** (ADR-011): agents poll their
   configured server's manifest and self-replace only from artifacts
   that server embeds, digest-verified; there is no third-party update
   channel and no telemetry beyond the agent's normal connection.

### Crypto choices

- Device identity: Ed25519 keypairs. In M0 the agent key lives in a state
  file with restrictive permissions (best-effort on Windows; tracked in
  RISKS.md); TPM-backed storage on Windows from M3.
- Host password hashing: argon2id with a per-host random salt, verified on
  the host (M3).
- TURN credentials: ephemeral HMAC (RFC 5766 REST API), short TTL, minted by
  the server per connection (M1).
- Admin sessions: TOTP + signed cookie, constant-time comparisons (M3).

### Threat snapshot (STRIDE-lite; full review per milestone in docs/SECURITY.md)

| Threat | Mitigation |
| --- | --- |
| Spoofed host/controller toward the server | device keypairs + server registry (M3) |
| Spoofed controller toward a host | pairing code + host-local trusted-device list (M3) |
| Tampered signaling | TLS; session-setup signatures (M3) |
| Media interception | DTLS-SRTP only; no plaintext mode exists |
| Server compromise | no host passwords or trusted lists on the server; audit log; admin creds rotation |
| Surveillance of an assisted user | invariant 3; capability capped by construction |

## Alternatives considered

- **Server-side password verification** (classic VNC-relay style): rejected —
  centralizes the most sensitive secret and makes server compromise
  catastrophic.
- **Mandatory server-mediated media relay:** rejected as the default — P2P
  DTLS-SRTP with TURN fallback keeps the server out of the media path; a
  forced-relay policy for managed hosts may be added later with its own ADR
  if a real need appears.
- **Anonymity toward the server:** out of scope — the owner operates the
  server. The design protects the owner's machines and keeps assisted users
  honestly informed; it does not hide the owner from themselves.

## Consequences

+ The worst single-point compromise (the public server) cannot unlock any
  host.
+ Assisted users get visible, consented sessions by construction.
− Pairing makes first use two-phase; accepted UX cost for the trust gain.
− Agent-side enforcement means policy code lives on many platforms;
  mitigated by one shared policy package plus per-platform tests from M3.
