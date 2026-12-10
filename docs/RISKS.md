# Known risks and gaps

Updated every milestone. "Accepted" means consciously shipped in that
milestone with a scheduled fix.

## M3c

- **Admin plane trusts whoever holds the TOTP secret or SQLite state.** The
  secret prints once (provisioning URI) and lives in the `meta` table; the
  same log/DB reader already owns every device key, so no new trust tier is
  created — but operators must treat the first boot log as sensitive.
- **No admin-side session revocation list.** Signed cookies are valid until
  expiry (12 h); rotating the TOTP secret (future admin action, M4) invalidates
  them all. Until then, restarting with a fresh `meta` row is the blunt reset.
- **Mode/rename take effect at next registration**, not mid-session; live
  enforcement (session kill, disable) lands with M4 device-policy work.

## M3b

- **Real LE issuance is deployment-verified, not CI-verified.** The dev
  environment has no public domain; CI covers manager wiring, redirect
  behavior, challenge HostPolicy, and the per-connection failure mode of a
  missing certificate. First production domain should watch the log for
  `TLS mode (Let's Encrypt autocert)` and the acme cache dir.
- **Per-IP limits behind a reverse proxy.** Without trusted-proxy support,
  all proxied clients share one bucket (and one 429 experience). The
  router deliberately does not read `X-Forwarded-For`; adding proxy
  awareness is a documented, deliberate step for whoever deploys one.
- **Rate limits are in-memory.** Restarting the server resets buckets; a
  determined flooder pays one burst window per restart. Accepted: the
  deployment is one owner, and the limits exist to blunt opportunistic
  floods, not adversarial attrition.

## M3a

- **TOFU first-use trust.** Whoever connects with an unregistered device id
  first binds their key to it. For LAN-single-owner use this is acceptable;
  the operator audits new devices via the `device key registered (first
  use)` log line. A proper first-pairing token plus admin-plane key reset
  land with M3c.
- **Password plaintext at rest on the host.** `<state>/password.json`
  (0600) deliberately stores the plaintext so the operator can recover it
  on restart; the file sits next to `agent.json`, which already holds the
  Ed25519 seed — anyone able to read one owns the host anyway.
- **No online rate limiting yet.** Argon2id costs the host ~100 ms per
  offer; a hostile LAN peer could spam offers to burn CPU. Dedicated
  signaling + auth rate limits are M3b, together with TLS.
- **Operator-set passwords.** `-password hunter2` defeats the entropy of
  the generated default; the README warns, the tool does not police.
- **`-pin` alias.** Existing scripts keep working, but 6-digit passwords
  through argon2id are still weak secrets; the deprecation warning asks
  operators to move to `-password`.

## M2

- **PIN guards typing now.** Whoever holds the pairing PIN can control a
  managed host's mouse and keyboard (or an assisted host started with
  `-allow-input`). Accepted for M2; M3 replaces the shared PIN with
  per-device argon2id credentials and session capabilities.
- **Consent is a flag, not a prompt.** On assisted hosts, `-allow-input` is
  checked once at agent start; there is no per-session host-side consent
  prompt yet (tray/notification flow planned with the host UI in M3+).
  The controller always shows a red CONTROL badge while control is on, and
  the host audit-logs every enable + event count.
- **Windows-only injection.** `input.NewInjector` returns nil elsewhere and
  input stays disabled (visible in the agent log); Linux/macOS injection
  (uinput/CGEvent) lands with M5 platform work.
- **No per-event rate limiting.** A hostile controller could flood input
  events; the DataChannel bound and cheap validation keep the cost small.
  Dedicated limiting rides with M3 hardening.
- **KeyboardEvent.code → VK table.** Physical-key mapping matches the US
  layout; non-US keyboard layouts will see wrong characters for punctuation
  keys (letters/digits are stable). A scancode-set or UNICODE injection path
  is the M5 fix if it matters in practice.

## M1

- **Unauthenticated signaling.** Any client can claim any device id and
  receive signaling for it; view sessions are gated only by the pairing PIN.
  Accepted for M1; closed in M3 (device keypairs + argon2id passwords). The
  PIN lives in the agent log and in memory only. **Never expose an M1 server
  to the internet.**
- **Plaintext dev default.** The server speaks plain HTTP/WS. TLS + Let's
  Encrypt autocert slipped from M1 to M3 (M1 was scoped LAN-only to keep the
  media path small). The media path itself is DTLS-encrypted end to end.
- **Pairing PIN ≠ authentication.** It gates the view session only; it does
  not identify the controller. Treat it as a screen-guard, not a login.
- **PIN visibility.** The PIN is printed to the agent log; anyone who can
  read the host's log can watch the screen. Mitigation: `-pin` flag and a
  secure display path (admin UI) are planned for M3.
- **JPEG bandwidth.** ~25–60 Mbps at 1080p/15fps/q70 — LAN-only by design;
  a real video codec (hardware H264) is the M2+ answer, with an explicit
  CGO decision to be made then (ADR to follow).
- **Capture CPU.** Full-frame GDI capture + JPEG costs ~30–50% of one core
  at defaults. `-fps`/`-jpeg-quality` are the M1 knobs; dirty-region capture
  is the later optimization.

## M0

- **Agent identity on disk.** The Ed25519 seed is stored as JSON
  (`agent-state/agent.json`, mode 0600). Windows enforces the mode only
  weakly; TPM-backed storage is planned for M3.
- **No message queuing.** Signaling is ephemeral: if a peer is offline,
  messages fail with `peer-offline` instead of being queued. By design.
- **SQLite backup window.** Single-file WAL database; copy the `.db` (+
  `-wal`, `-shm`) while the server is stopped, or use the SQLite backup API
  (planned for the admin UI backup command).

### Resolved

- ~~Windows CGO helper for capture~~ — M1 chose pure-Go GDI capture instead
  (ADR-003); no CGO anywhere, single static binary preserved.
