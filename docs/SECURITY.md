# Security policy and milestone review

OpenRelay is a remote-control system; security properties are design
constraints (see [ADR-002](adr/ADR-002-security-model.md)). This file carries
the STRIDE-lite review, updated at the end of every milestone.

## Reporting

Self-hosted personal project: open a GitHub issue for non-sensitive problems;
contact the maintainer privately for anything exploitable before public
disclosure.

## Invariants

See ADR-002 §Invariants. Every PR description must state which invariants the
change touches, or "none".

## STRIDE-lite review — M0 (foundation)

Scope: repo scaffold, HTTP server (healthz/stats/static), WebSocket signaling
relay, SQLite device registry, agent stub. **No authentication, no TLS in the
dev default, not internet-safe.**

| Category | Current state | Disposition |
| --- | --- | --- |
| Spoofing | `hello` accepts any client-generated device id | Accepted for M0; device keypairs land in M3. Do not expose an M0 server to the internet. |
| Tampering | plaintext WS/HTTP in dev mode | LAN-only dev; autocert/TLS lands M1 |
| Repudiation | no audit log yet | M3 (admin logins, sessions, config edits) |
| Information disclosure | relayed payloads are opaque; logs contain ids, never payloads | OK for M0 |
| Denial of service | 1 MiB message cap, 10 s hello timeout, id conflict replaces stale session | Partial; rate limiting lands M3 |
| Elevation of privilege | no privileged operations exist yet | n/a in M0 |

Accepted risks and gaps are tracked in [RISKS.md](RISKS.md).
