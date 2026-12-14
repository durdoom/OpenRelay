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

## STRIDE-lite review — M3a (passwords + key-authenticated registration)

Scope: argon2id device passwords replacing the pairing PIN (ADR-005);
Ed25519 hello-key binding, TOFU registration, and per-connection
challenge/response for hosts.

| Category | Current state | Disposition |
| --- | --- | --- |
| Spoofing | hello enforces id = sha256(pubkey)[:16]; known devices sign a fresh per-connection challenge; key mismatch rejected with a WARN audit line and never displaces the owner | closed for registered devices; TOFU first-use registration is the accepted residual (see RISKS) |
| Tampering | offers carry the password through the DTLS-protected session later; the password check is argon2id with constant-time comparison on the host | OK |
| Repudiation | host audit: password source at start, `device key registered (first use)` on the server at TOFU, `device authenticated` per connect; denials log `bad-password` | OK; admin plane (M3c) moves audit into SQLite |
| Information disclosure | password hash never leaves the host; plaintext transits only inside the offer envelope (relayed opaquely, not logged, not stored); password.json is 0600 | plaintext-at-rest is the documented trade-off (0600 file already holds the device seed) |
| Denial of service | unchanged: a hostile controller can still spam hellos/offers; argon2id verification costs the host ~100 ms per offer — a flood of offers is a new, mild CPU vector | rate limiting lands in M3b |
| Elevation of privilege | guessing now means cracking argon2id: the secret never leaves the host and defaults to a 12-char unambiguous password (~70 bits); there is no online oracle that leaks faster than the host's verify rate | operator-set weak passwords are the residual; README says so |

M3a-specific accepted risks: TOFU trusts the first-seen key binding
(operator audits from logs); `-pin` alias keeps existing scripts working
through the same argon2id pipeline; TLS still pending (M3b) — LAN-only
until then.

## STRIDE-lite review — M3b (TLS autocert + rate limits)

Scope: opt-in HTTPS via Let's Encrypt autocert (`domain` config, ADR-007)
and token-bucket limits — per-remote-IP on the server's `/ws`, per
-controller offer budget on the agent.

| Category | Current state | Disposition |
| --- | --- | --- |
| Spoofing | unchanged (M3a device keys) | — |
| Tampering | in TLS mode signaling (offers, passwords, SDP) is protected from on-path tampering end to end of the TLS hop; in plain mode it remains readable/modifiable on-path | LAN-only without a domain, documented |
| Repudiation | unchanged + rate-limit denials are counted (`429`s, agent `rate-limited` replies, offer budget in session audit) | OK |
| Information disclosure | device passwords and offers stop crossing the wire in cleartext in TLS mode; the ACME cache dir is local state | OK |
| Denial of service | `/ws`: 30/min burst 20 per IP, over-bucket = immediate 429; agent: 6 offers/min burst 6 per controller, over-budget refused **before** argon2id — the ~100 ms/offer CPU amplifier is gone | dedicated admin-login limits land with M3c on the same limiter |
| Elevation of privilege | unchanged | — |

M3b-specific accepted risks: real certificate issuance is exercised at
deployment (the dev verification covers wiring, redirect, and per-connection
failure modes — no public domain in CI); per-IP keys mean reverse-proxy
deployments get per-proxy granularity unless a trusted-proxy middleware is
added deliberately (commented in the router, ADR-007).

## STRIDE-lite review — M3c (admin plane, TOTP, audit log)

Scope: the opt-in admin listener (`admin_addr`, ADR-008) — TOTP login,
HMAC-signed session cookies, device management, key reset, audit trail.

| Category | Current state | Disposition |
| --- | --- | --- |
| Spoofing | admin session = HMAC-SHA256-bound signed cookie keyed by the TOTP secret (12 h TTL, HttpOnly, SameSite=Strict); TOTP verified constant-time with one-step backward skew | OK |
| Tampering | cookies are MAC-protected; mutations validate input (mode whitelist, name length) before touching the store; every change is audit-logged | OK |
| Repudiation | durable audit table (logins incl. failures, device.update, device.key_reset, secret creation) in SQLite — survives restarts; attempted codes deliberately not logged | OK |
| Information disclosure | admin API exposes key fingerprints, not raw keys; the TOTP secret prints once (provisioning) and lives in the same SQLite state as everything else — stated trust boundary; UI served with Cache-Control: no-store | accepted (log-reader = owner) |
| Denial of service | login rate-limited 5/min burst 5 per IP before TOTP work; admin listener is separate from the main one, so admin floods cannot starve signaling | OK |
| Elevation of privilege | admin plane disabled by default; the only escalation is possessing the TOTP secret or a valid cookie — same trust tier as the SQLite state | accepted, documented |

M3c-specific accepted risks: no per-attempt lockout beyond the IP limiter
(online guessing stays hopeless: 6 digits, 30 s windows, ≤600 tries/hour);
no admin TLS on the listener itself (loopback/LAN bind is the documented
deployment); live session kill and device disable-until-M4 (mode/rename
take effect at next registration, not mid-session).

### Amendment round (QR, remember-browser, main-listener mount, kick/delete)

| Category | Current state | Disposition |
| --- | --- | --- |
| Spoofing | remember-browser extends the cookie TTL to 30 days, but the HMAC still covers the expiry — only the server can mint the long-lived variant; the trusted login is audit-logged (`totp ok (trusted browser, 30d)`) | OK |
| Information disclosure | the TOTP provisioning now prints a QR sheet to the **terminal** at first start — same secret, same one-time property, now also visually scannable; `-admin-qr` re-prints it to the operator's own console | accepted (console reader = owner, unchanged boundary) |
| Spoofing / DoS | the admin plane now also answers on the **main listener** under `/admin/` — every route stays behind TOTP + the per-IP login limiter; the dedicated `-admin-addr` listener remains for isolated deployments; the ACME plain-HTTP listener never serves admin routes | accepted (single-owner LAN model, ADR-002; documented in ADR-008 §7) |
| Tampering / Repudiation | new device ops `kick` and `delete` are audited (`device.kick`, `device.delete`); delete auto-kicks live connections so revocation cannot leave a ghost session | OK |


## STRIDE-lite review — M4a (file transfer)

Scope: the or-files DataChannel (ADR-009): upload into the host's
Transfers directory, download out of it, control-gated like input.

| Category | Current state | Disposition |
| --- | --- | --- |
| Spoofing | transfers ride the established, password-gated peer connection; no new identifiers or trust decisions | OK |
| Tampering | sha256 verified host-side before an upload commits and delivered with every download for the controller to verify; chunk stream cannot commit partially (size-checked, .part rename only after digest match) | OK |
| Repudiation | completed transfer count lands in the session-close audit line (transfers=N); the transfer dir itself shows what arrived | OK |
| Information disclosure | downloads are served **only** from the Transfers directory (name sanitized again at open + resolved-path prefix check) — the controller cannot read arbitrary host files; the directory path is revealed to the connected controller by design (it is the exchange point) | OK |
| Denial of service | per-file size cap (default 2 GiB) enforced at offer time and at write time (overrun aborts); one transfer per direction; unknown channel labels ignored; junk chunks without an active upload are counted, not processed | OK |
| Elevation of privilege | uploads cannot escape the directory (separators/dots/reserved names sanitized, collision uniquified, never overwrites); files are written as regular user-owned files, no execution | OK |

M4a-specific accepted risks: the Transfers directory is the shared
exchange point — whoever controls the host filesystem can see whatever the
controller dropped there (it is the owner's machine); download listing is
flat (no subdirectories); large-file hashing holds the whole payload in
controller memory for the digest (fine at the 2 GiB cap for typical
assistance payloads, revisit with streaming if ever needed).

## STRIDE-lite review — M4b (terminal)

Scope: the or-term DataChannel (ADR-009): a real shell in a Windows
pseudoconsole on the host, control-gated like input, xterm.js renderer.

| Category | Current state | Disposition |
| --- | --- | --- |
| Spoofing | the terminal rides the established, password-gated peer connection; no new identifiers or trust decisions | OK |
| Tampering | shell I/O is raw bytes over the session DataChannel; the shell command line is operator-configured (`-term`), not controller-influenced; resize is the only text frame and only carries two numbers | OK |
| Repudiation | shell starts are audited with a loud host-side warning (`TERMINAL SESSION STARTED`) and counted in the session-close audit line (`term_sessions=N`) | OK |
| Information disclosure | the controller sees exactly what a local console user would see (shell output, scrollback) — this is inherent to the feature and equivalent to granting input control; nothing beyond the session leaks | OK |
| Denial of service | one shell per session, killed on channel close (ConPTY close + Terminate + handle cleanup are idempotent); pending stdin capped at 64 KiB; a shell exiting naturally closes the channel instead of hanging | OK |
| Elevation of privilege | the shell runs with the agent's own (already local, interactive) privileges — no new privilege boundary is crossed; the terminal is control-gated (managed, or assisted + AllowInput) and explicitly disabled unless `-term` names a shell | OK |

M4b-specific accepted risks: an approved terminal is full code execution
on the host by definition — the consent gate and audit trail are the
controls, nothing else; on Windows the shell inherits the agent console's
elevation level, so an elevated agent grants an elevated terminal (the
README documents running the agent as a normal user).

## STRIDE-lite review — M4c (audio)

Scope: the or-audio DataChannel (ADR-009): one-way loopback of the
host's default render endpoint to the controller, session-grade consent.

| Category | Current state | Disposition |
| --- | --- | --- |
| Spoofing | audio rides the established, password-gated peer connection; no new identifiers or trust decisions | OK |
| Tampering | the stream is one-way raw PCM; the controller cannot influence the host (inbound frames are counted as violations); the browser plays whatever arrives — a malicious host is out of scope (it owns the machine it projects) | OK |
| Repudiation | every capture start is audited twice: a loud host-side warning (`AUDIO CAPTURE STARTED`) and the per-session counter (`audio_sessions=N` in the session-close line) | OK |
| Information disclosure | the controller hears exactly what a person next to the host would hear — inherent to the feature; capture is playback-loopback only, never the microphone; nothing leaves the session | OK |
| Denial of service | one capture per channel, killed with the channel; frame-sized messages only; congestion drops whole frames host-side instead of queueing (2 MiB cap) | OK |
| Elevation of privilege | capture runs inside the agent process with no new privileges; `-audio=false` removes the channel entirely; non-Windows agents have no provider and answer unsupported | OK |

M4c-specific accepted risks: session-grade consent means the device
password grants sound, not just pixels — operators who must not hear the
host should not get the password; the host-side "capture started"
notification is a log line today (an on-screen toast is future work); the
wire format is uncompressed PCM (~768 kbps mono) — bandwidth, not
secrecy, is the constraint, and codecs (opus) are deferred (ADR-009).

## STRIDE-lite review — M4d (session recording)

Scope: browser-side MediaRecorder over the projection canvas (+ audio
tap); no new channels, no host involvement.

| Category | Current state | Disposition |
| --- | --- | --- |
| Spoofing | nothing to spoof: no new identifiers, channels, or trust decisions — the recorder consumes streams the controller already has | OK |
| Tampering | the clip is generated locally from received frames; the host cannot alter or inject into it beyond what it already projects | OK |
| Repudiation | recording is a controller-local action, invisible to the host by design (ADR-009); the downloaded file lives in the operator's browser | OK |
| Information disclosure | a recorded session contains everything the operator could already see/hear — no escalation; the operator is already trusted with the projection | OK |
| Denial of service | recorder failure cannot affect the session (isolated try/catch, media resources released on stop) | OK |
| Elevation of privilege | none: no new privileges, no host code paths | OK |

M4d-specific accepted risks: the host cannot detect or consent to being
recorded — this is inherent to projecting pixels and sound to an
untrusted client and is documented as such (ADR-009); operators with
confidentiality requirements must treat any authorized viewer as able to
record.

## STRIDE-lite review — Wake-on-LAN (admin action)

Scope: the agent advertises its primary interface MAC in hello
(`wol_mac`); the hub stores it; the admin plane broadcasts a magic
packet (`POST /admin/api/devices/{id}/wake`, internal/wol).

| Category | Current state | Disposition |
| --- | --- | --- |
| Spoofing | the MAC travels inside the authenticated hello (device key challenge, ADR-005) and is normalized/validated (12 hex) before storage; a controller cannot set it (rejected) | OK |
| Tampering | the packet is fixed-format (6×FF + 16×MAC) over UDP broadcast; nothing attacker-controllable beyond the stored MAC, which only the device itself (or an admin, via no exposed setter) can change | OK |
| Repudiation | `device.wake` audit row carries device id, MAC, and frame count; failures are not audit-logged (nothing happened) and do log a WARN server-side | OK |
| Information disclosure | the magic packet contains a MAC the local LAN already knows; the endpoint response exposes nothing beyond the stored MAC; admin devices listing now carries `wol_mac` (same trust tier as the key fingerprint) | OK |
| Denial of service | wake is TOTP-gated like kick; the broadcast is a handful of small datagrams (one per interface) per explicit admin click — no amplification, no loop | OK |
| Elevation of privilege | none beyond the admin plane itself: waking a machine is a power action an operator could otherwise perform by walking to the box; the packet only works on the hub's own LAN segment | accepted |

WoL-specific accepted risks: the packet wakes the machine unconditionally
once the MAC is stored (an operator with admin access can power on a
device — that is the feature); routers on other segments (routed VPN
setups) must forward WoL themselves — the hub does not proxy beyond its
LAN; a spoofed MAC stored by a compromised *device* could wake a machine
it claims — bounded because MACs are only stored from key-authenticated
hellos.

## STRIDE-lite review — Session audit (agent-reported sessions)

Scope: the agent's `report` envelope (hub-consumed, welcome-gated
capability), the hub's clamp/identity gates, the `sessions` table
(migration v4), and the admin plane's `GET /admin/api/sessions` +
Sessions section.

| Category | Current state | Disposition |
| --- | --- | --- |
| Spoofing | only key-authenticated hosts may report, and only about themselves (`Device` must equal the authenticated connection id); controllers are rejected; capability comes from the hub's own welcome, so nothing client-supplied turns reporting on | OK |
| Tampering | counters are clamped (floors at 0/−1, duration capped at a week), timestamps must be ordered; the report supplements but never replaces server-side facts (registrations, logins, admin actions) | accepted: an agent could still lie upward within the clamps — the reporter is the device owner's own machine, and the trust anchor (device key) already governs everything the device does |
| Repudiation | sessions now leave a durable trail keyed by device+controller+time; the report is one row per finished session, appended (no update/delete path) | OK |
| Information disclosure | the admin API gains session history: which controller viewed which device, when, how long, how much media, how much input — same trust tier as the rest of the admin plane (TOTP-gated); the wire payload crosses only the agent↔hub TLS/signaling channel | OK |
| Denial of service | reports are one small envelope per session close (not per frame); identity checks and clamping run before the sink; a report flood is bounded by the offer rate the agent itself enforces (ADR-007) | OK |
| Elevation of privilege | none: read-only surface inside the existing admin plane; no new writes beyond the audit table | OK |

Session-audit accepted risks: best-effort delivery — a session that ends
because the signaling connection died loses its report row (under-
reporting, never over-reporting); p2p media bytes are invisible to the
relay path (`bytes_tx` = −1); devices on pre-report agents leave no rows
until they upgrade.

## STRIDE-lite review — controller access tokens (ADR-012)

Scope: `POST /api/controller-auth` (TOTP code → token), the token in
controller hellos, the hub's verifier gate, and the removal of the
argon2id device password from agents (the offer `password` field stays
wire-compatible but is always empty from new bundles).

| Category | Current state | Disposition |
| --- | --- | --- |
| Spoofing | controller hellos are rejected with bad-auth before registration unless they carry a token HMAC-signed with the admin TOTP secret (domain-separated from admin cookies — one cannot impersonate the other); hosts are unchanged (device keys + challenge) | OK |
| Tampering | the token value is covered by the HMAC and carries a server-set expiry (30 days); the per-IP 5/min budget on the code exchange keeps 6-digit brute force hopeless (same math as the admin login) | OK |
| Repudiation | failed code exchanges are rate-counted (429s); token-issued sessions are visible in the session audit (agent reports); token issuance itself is not audit-logged yet | deferred: an `access.token` audit row would close this — noted in roadmap follow-ups |
| Information disclosure | the gate moves from "anyone holding a device password" to "anyone holding a hub-issued token"; `/api/devices` remains name/platform/online only; a tokenless probe learns only the rejection | OK |
| Denial of service | the verifier runs before registration work; rejection is one envelope + close; the admin plane's own login limiter is untouched | OK |
| Elevation of privilege | **the model change**: whoever holds the admin TOTP can view/control every registered host — previously bounded per device by separate passwords. Accepted by the owner: the operator is the same single person; the hub already terminates all signaling and could issue itself offers (ADR-002); a compromised *controller browser* now holds a 30-day view pass instead of one device's password — but the browser already held the pixels and could re-offer at will | accepted, documented |

Controller-token accepted risks: the hub is now the single gate — a
compromised hub can mint tokens (it could already manipulate sessions);
a stolen localStorage token grants view access until expiry (mitigation:
admin secret rotation invalidates all tokens at once; the code-exchange
endpoint is rate-limited); old cached controller bundles still send a
device password — new agents ignore it, new controllers fail against
not-yet-updated agents with `bad-password` until auto-update (ADR-011)
completes.

## STRIDE-lite review — remote deploy over WinRM (ADR-014)

Scope: `POST /admin/api/deploy` (admin-plane only), the WinRM client,
the WMI/DCOM bootstrap for WinRM-less targets, and the transient
handling of the operator's target-admin credentials.

| Category | Current state | Disposition |
| --- | --- | --- |
| Spoofing | the endpoint sits behind the admin TOTP cookie like every admin action; the target authenticates the operator via NTLM challenge/response | OK |
| Tampering | the install script is generated by the hub itself (URLs from its own config, never from request input); commands travel as `-EncodedCommand` blobs — no shell-quoting surface; the operator's input is length- and control-character-bounded and single-quoted into PowerShell literals | OK |
| Repudiation | every deploy writes a `device.deploy` audit row (host, user, result); credentials are excluded by construction | OK |
| Information disclosure | credentials are transient (request-scoped, never stored/logged/audited); NTLM does not put the password on the wire, but the target sees the NTLM hash — identical to any Windows remote-admin workflow; the install script reveals only the hub's own URLs | OK |
| Denial of service | deploys are synchronous with a 10-minute command cap; the admin plane is single-operator by design; no unbounded loops (bootstrap polls are fixed at 5 tries) | OK |
| Elevation of privilege | **the pivot risk**: the operator (or whoever holds the admin TOTP) can aim admin credentials at arbitrary hosts from the hub — the hub becomes an execution springboard. Accepted: it is the same trust anchor that already mints view tokens (ADR-012) and terminates all signaling (ADR-002); the operator could run the identical commands from any workstation | accepted, documented |

Remote-deploy accepted risks: a compromised hub during an active deploy
holds live admin credentials in memory (window bounded to the request);
the WMI bootstrap widens the attack surface only toward hosts the
operator could already reach with the same credentials; workgroup
targets get Public-profile rules scoped to the local subnet
(`SkipNetworkProfileCheck`), not a blanket enable.

## STRIDE-lite review — single admin entry (ADR-015)

Scope: `GET /admin/api/controller-token` (silent view-token mint off
the admin session), the `/?device=<id>` deep link, and the new gate on
the public controller API (`/api/devices`, `/stats`) — the owner's
requirement: **nothing is visible without auth**.

| Category | Current state | Disposition |
| --- | --- | --- |
| Spoofing | the gate accepts only a valid admin session cookie or a valid controller token (same HMAC secret, domain-separated); the silent mint is itself behind the admin cookie check | OK |
| Tampering | no new writes: the gate covers reads only; the mint endpoint reuses the admin `auth` wrapper verbatim | OK |
| Repudiation | token mints via TOTP exchange were already implicit in every login; the silent mint is the same issuance with a different transport — no separate audit trail needed (the admin login row already marks the session) | OK |
| Information disclosure | `/api/devices` and `/stats` answer 401 to anonymous readers (fail closed — a deployment without the admin plane serves nothing); device names/platform/online now reach only authorized readers; the deep link carries an opaque device id, never a name | OK |
| Denial of service | the gate is a header/cookie check on two cheap endpoints; no new rate-limit surface | OK |
| Elevation of privilege | **the model change**: a logged-in admin browser now holds a view token without a second prompt — the browser that could already redeploy every host (ADR-014) gains view access to all of them. Accepted: same single-operator trust anchor as ADR-012's consolidation; an anonymous visitor gets strictly less than before | accepted, documented |
