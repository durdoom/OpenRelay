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

## STRIDE-lite review — M1 (view-only)

Scope: screen capture → JPEG → chunked WebRTC DataChannel streaming (ADR-003),
controller offer flow, pairing PIN, `/api/devices`.

| Category | Current state | Disposition |
| --- | --- | --- |
| Spoofing | device ids still client-generated; **PIN gates view sessions** (constant-time check, whitespace-normalized) | PIN is interim (ADR-003); device keypairs + argon2id land in M3 |
| Tampering | media path is DTLS-encrypted end to end (WebRTC); signaling still plaintext on dev deploys | TLS/autocert still pending (M1 was scoped LAN-only); do not expose to the internet |
| Repudiation | session start/stop logged with peer ids | audit trail lands M3 |
| Information disclosure | view sessions require the PIN printed in the agent log; `/api/devices` exposes names/platform/online only | acceptable on a LAN the owner controls; screen contents reach any controller holding the PIN — treat the PIN as the screen |
| Denial of service | frames dropped under backpressure (agent never queues); unchanged 1 MiB signaling cap | rate limiting M3 |
| Elevation of privilege | view-only: no input reaches the host | input control (M2) must introduce per-session authorization — designed against ADR-002 then |

M1-specific accepted risks: PIN is printed to the agent log (should be shown
securely to the owner only); PIN never touches disk; a view session is
replaced, not multiplexed, when a second controller offers.

## STRIDE-lite review — M2 (input control)

Scope: mouse/keyboard injection via `user32!SendInput` (ADR-004), input
events as text frames on the media DataChannel, managed/assisted consent
rules, host-side audit logging.

| Category | Current state | Disposition |
| --- | --- | --- |
| Spoofing | unchanged: device ids client-generated, PIN gates sessions | M3 device keys; the PIN now guards *typing*, raising its value |
| Tampering | input events share the DTLS-encrypted channel; host validates every event (kind, ranges, known keys) and drops bad ones by counter | OK; injection failures never crash the session |
| Repudiation | host audit trail: `INPUT CONTROL ENABLED` (Warn) at session start, `input_events`/`input_bad` counters at close; mode + consent flag logged at agent start | keystroke-level logging deliberately omitted (a log keylogger is its own risk) |
| Information disclosure | no new disclosures; `/api/devices` now carries the mode the agent advertises | OK |
| Denial of service | input events are rate-bounded by the DataChannel; malformed events cost a parse + counter | dedicated input rate limiting deferred to M3 |
| Elevation of privilege | **the M2 risk**: a PIN holder can type into the host. Mitigations: host-side authorization (managed = owner's choice, assisted = explicit `-allow-input` consent), red CONTROL badge, audit log | M3 per-device credentials + session capability tokens (ADR-004 §Consequences) |

M2-specific accepted risks: the consent "UI" is a command-line flag plus a
controller-side badge — a real host-side consent prompt (tray/notification)
is future work; Windows only (other platforms cannot inject yet); wheel and
mouse-button range checks exist but injection itself trusts the desktop
session the agent runs in.

