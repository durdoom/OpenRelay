# ADR-008: M3c — admin plane with TOTP and the audit log

Date: 2026-12-10
Status: accepted (amended 2026-12-10: QR enrollment, remember-browser,
main-listener mount, device delete/kick — see §7)

## Context

After M3a/M3b the operator manages the deployment through log files and a
SQLite browser: no way to see devices with their keys and last-seen times,
no way to fix a bad device name or disable a compromised host, no durable
audit trail beyond stdout logs. M3c adds a small **admin plane**: a
separate HTTP listener, TOTP-authenticated, writing an audit log. The
project is single-owner by design (ADR-002); the admin plane serves that
one owner, not a multi-tenant product.

Design forces:

- The main listener serves untrusted LAN/internet traffic (controllers,
  agents). Admin credentials must never ride the same listener.
- The owner asked for "admin TOTP" in the original spec; a server-held
  TOTP secret (RFC 6238, 30 s step, 6 digits) is the right weight — no
  password DB, no password reset flow, one secret in one file.
- Session auth for the admin UI must survive server restarts without a
  session store; signed cookies do that with zero extra state.

## Decision

### 1. Separate listener, disabled by default until configured

`admin_addr` (`OR_ADMIN_ADDR`, flag `-admin-addr`) — when **empty
(default)**, no admin listener exists; the admin plane is compiled in but
never bound. Production deployments set it to `127.0.0.1:9090` (loopback
bind recommended; LAN bind acceptable for the home-LAN case) — never
`:`, never forwarded through the main router. The admin router shares
nothing with the main one: different process-level listener, no shared
routes, no cookie overlap.

### 2. TOTP as the admin credential

- The server generates an RFC 6238 TOTP secret (20 random bytes,
  base32) at first admin start, persists it in the SQLite `meta` table
  (`admin_totp_secret`), and prints a `otpauth://` provisioning URI once
  in the server log. The owner scans it with any authenticator app;
  the secret never leaves the server except that one log line.
- Login: `POST /admin/api/login {"code":"123456"}` → constant-time
  verify against the current TOTP step **plus one step of skew
  backwards** (clock drift tolerance, no forward skew — a replayed code
  from the future is never accepted; the RFC allows ±1 window, we keep
  the generous side toward the human, the strict side toward replay).
- Rate limiting: 5 login attempts/min burst 5 per remote IP on the same
  limiter machinery (ADR-007). A 6-digit code space with 30 s windows and
  this limit makes online guessing hopeless (≈ 10⁻⁹ per attempt, ≤ 600
  guesses/hour).
- Success sets an **HMAC-signed session cookie**
  (`or_admin=<expiry-nonce-hexmac>`; HMAC-SHA256 over
  `admin-session:<expiry>:<nonce>` with the TOTP secret as the key,
  expiry 12 h, `HttpOnly; SameSite=Strict; Secure` when the listener is
  TLS-terminated — Secure is set only if the request arrived over TLS to
  keep loopback-HTTP logins working). Logout clears it. There are no
  server sessions to store; expiry is enforced inside the cookie
  verification.
- Failed logins are audit-logged (see below); the log deliberately does
  not include the attempted codes.

### 3. Audit log in SQLite

New table (migration v2, additive):

    audit(id INTEGER PRIMARY KEY, ts INTEGER NOT NULL,
          actor TEXT NOT NULL, action TEXT NOT NULL, details TEXT NOT NULL)

- `actor`: `admin` (after successful login), `admin-failed` (failed
  login), or `server`.
- M3c events: `admin.login`, `admin.login_failed`, `admin.logout`,
  `device.rename`, `device.mode`, `device.key_reset`,
  `session.kill`. Existing log-file lines remain the full verbose trail;
  the audit table is the structured, durable subset an operator or a
  future UI can query.
- The store exposes `Audit(ctx, actor, action, details string)` and
  `ListAudit(ctx, limit int)` (newest first, capped 500). Audit writes
  are best-effort: a failed write logs a WARN and never blocks the
  admin action itself.

### 4. Admin endpoints (JSON, under `/admin/api/…`)

| Endpoint | Auth | Purpose |
| --- | --- | --- |
| `POST /admin/api/login` | rate-limited, no session | body `{"code"}`; sets the signed cookie |
| `POST /admin/api/logout` | session | clears the cookie, audits |
| `GET /admin/api/session` | session | `{"authenticated":true}` probe for the UI |
| `GET /admin/api/devices` | session | full registry: id, name, platform, mode, online, **pubkey fingerprint (sha256[:16], hex), first/last seen** — everything the public API hides |
| `PATCH /admin/api/devices/{id}` | session | body `{"name"?,"mode"?}` — rename / switch mode (audited) |
| `POST /admin/api/devices/{id}/reset-key` | session | clears the stored pubkey → next connect re-runs TOFU (audited; the recovery path for the M3a TOFU residual risk) |
| `GET /admin/api/audit?limit=N` | session | newest audit entries |

Session kill (`session.kill`) is deferred to M4: the hub would need a
kill-channel per connection; listing active sessions comes with it.

Mutations against the hub happen through the existing `DeviceStore`
surface (store methods); no new hub coupling. A renamed/disabled device
takes effect on the agent's next registration (live enforcement arrives
with the M4 device-policy work; the registry is the source of truth for
display now).

### 5. Admin UI

A single embedded HTML page at `/admin/` (vanilla JS + fetch, ~200
lines, no build step, served from Go — not the React bundle): login form
→ devices table (with key fingerprints, mode, online dot, rename/mode
/reset-key controls) → audit tail. Minimal by intent: the operator's
tool, not a product surface; the React controller keeps serving users.

### 6. What does NOT change

- The main listener, signaling, and controller flows are untouched.
- Device keys/passwords/consent semantics are untouched; the admin plane
  manages the registry, not live sessions (until M4).
- No TLS on the admin listener itself: loopback or LAN bind by the
  operator; TLS-terminating an extra listener is deployment work
  (documented), not server code.

## Consequences

- The owner gets durable audit + device management without SSH/SQLite.
- The TOTP secret is the admin credential: whoever reads the server log
  once (or the meta table) owns the admin plane — same trust boundary as
  the main SQLite state, stated plainly in SECURITY.md.
- Admin plane disabled by default keeps the zero-config LAN demo and the
  threat surface identical to M3b.
- M4 extends the audit vocabulary (sessions, transfers) and adds live
  session kill; the endpoint shape and auth are final now.

## Verification

- Unit: TOTP RFC 6238 vectors (8-byte counter variants), skew handling,
  HMAC cookie round-trip/tamper/expiry, login rate limit, audit round
  -trip, devices PATCH validation, reset-key flow, auth middleware
  (401 without/with expired cookie, 200 with valid).
- Integration: httptest admin server — login → cookie → devices →
  rename → audit shows entries → logout → 401.
- Live: server with `-admin-addr 127.0.0.1:9090`, provisioning URI in
  the log, browser login with a real authenticator, devices table,
  rename + mode switch visible in `/api/devices`, reset-key forcing a
  fresh `device key registered (first use)` line on the next agent
  reconnect, audit tail matching.

## 7. Amendment (same day, operator-feedback round): QR enrollment,
## remember-browser, main-listener mount, device delete/kick

First live deployment surfaced four frictions; each is addressed without
changing the security core:

1. **QR enrollment at first start.** The provisioning URI used to exist
   only as one JSON log line — hostile to hand-off into an authenticator.
   Now the first start prints a half-block QR sheet to the terminal
   (pure ASCII, no browser, `github.com/skip2/go-qrcode`, single-package
   dependency), followed by the raw URI for manual entry; `-admin-qr`
   re-prints it any time. `admin.New` reports `created` so callers choose
   the printing moment; rendering is presentation-only (the secret stays
   in the store; the structured log line is unchanged).
2. **Remember-browser.** `login {"code","remember":true}` mints the
   session cookie with a **30-day** expiry instead of 12 h (pre-checked
   box in the UI). The HMAC covers the expiry, so only the server can
   mint the long-lived variant — a client cannot extend its own session.
   Audit records `totp ok (trusted browser, 30d)`; TOTP is still typed
   once per month per browser.
3. **Admin plane under the main listener.** The server wraps its router
   in a mux that hands `/admin` and `/admin/` to the admin handler, so
   one URL serves controller and operator panel. This weakens the
   original "credentials never ride the main listener" separation —
   accepted deliberately: TOTP + per-IP login budget + SameSite=Strict
   cookie still gate every mutation, and the owner's LAN threat model
   (ADR-002) makes the separate-listener defense redundant for the
   single-owner case. The dedicated `-admin-addr` listener stays
   available for operators who want the isolation (bind it to loopback
   and firewall it as before). The ACME plain-HTTP listener never gets
   the admin routes.
4. **Device lifecycle operations.** The hub is wired in through a
   minimal `HubView` interface (`IsOnline`, `KickDevice`,
   `OnlineControllers`), which finally lights the Online column (it was
   always "offline" before — the API had no hub), adds
   `POST /admin/api/devices/{id}/kick` (drop the live signaling
   connection; the agent reconnects transparently, audited
   `device.kick`), `DELETE /admin/api/devices/{id}` (full revocation:
   row + trust gone, auto-kick when online, re-registers TOFU on next
   connect, audited `device.delete`), and `GET /admin/api/session` now
   reports connected controllers for the overview line. The audit tail
   gained `actor` (exact) and `action` (prefix) filters plus a limit
   choice.
