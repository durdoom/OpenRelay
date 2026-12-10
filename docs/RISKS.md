# Known risks and gaps

Updated every milestone. "Accepted" means consciously shipped in that
milestone with a scheduled fix.

## M4a (file transfer)

- **The Transfers directory is a flat exchange point.** Downloads are
  served only from `<state>/Transfers`, uploads land there with sanitized,
  uniquified names (never overwriting). Arbitrary-path reads/writes are
  deliberately out of scope; a "pick any file" flow would need a host-side
  native picker (M6 stretch candidate).
- **Controller hashing is whole-payload in memory.** The browser computes
  sha256 over the full file before an upload and over the assembled
  download before saving — fine at the 2 GiB cap for typical assistance
  payloads; a streaming digest (or webcrypto chunked hashing) is future
  work if large media files become a real use case.
- **No transfer notifications on the host yet.** Files appear in the
  directory; a Windows toast per completed transfer (like the planned
  audio indicator) is scheduled with the M4c notification work.
- **install-apk keeps waiting for this channel on Android** — the Android
  host does not implement the or-files label yet; wiring it (plus the
  sha256 hand-off to VerifyAPKFile) is M7-finalization work.

## M4b (terminal)

- **An approved terminal is full code execution.** The consent gate
  (managed, or assisted + AllowInput), the opt-in panel, and the audit
  lines are the controls; there is no command filtering or sandboxing.
  Documented in SECURITY.md's STRIDE review.
- **The shell inherits the agent's elevation.** On Windows an agent run
  as administrator yields an administrator terminal. Users should run the
  agent as a normal user unless they intend otherwise; a dedicated less-
  privileged account is the safer default for unattended hosts.
- **PTY teardown relies on Close ordering.** ClosePseudoConsole runs
  before TerminateProcess so a blocked reader wakes with EOF; if a future
  refactor reorders this, close hangs are possible. Covered by
  TestTerminalCloseKills.
- **No cross-platform terminal yet.** ConPTY is Windows-only; the
  non-Windows stub answers term-unsupported, and a Unix pty path (fork/
  exec + /dev/ptmx) is deferred until a concrete non-Windows host need.

## M4c (audio)

- **WASAPI COM activation is environment-sensitive.** CoCreateInstance
  of MMDeviceEnumerator was verified down to the class factory in
  development, but full activation (QI for IMMDeviceEnumerator) fails
  inside restricted/sandboxed processes — the live sound check must run
  on an unencumbered host. The channel degrades correctly: the agent
  answers the structured `audio-unavailable` notice and the UI surfaces
  it instead of pretending to be live.
- **Uncompressed PCM on the wire.** ~768 kbps mono per viewer; fine for
  LAN assistance, wasteful for many viewers or WAN. Opus encoding is the
  planned follow-up (ADR-009 defers codecs).
- **Session-grade consent is broad.** Anyone who can start a view
  session can hear the host. An on-screen "audio is being shared"
  indicator on the host (like a calling app) is future work; today the
  control is the audit log.
- **Headless CI cannot exercise WebAudio.** The browser-side playback
  path (AudioWorklet) only loads in non-headless browsers; e2e covers
  the channel/deny flow, not actual sound.

## M4d (recording)

- **The host cannot detect recording.** Projection is inherently
  recordable by the receiving end — REC adds nothing an OS-level screen
  recorder would not. Operators with confidentiality needs must gate the
  device password, not the recorder.
- **WebM/VP8 quality ceiling.** MediaRecorder's codec set varies by
  browser; the fallback is plain "video/webm" without codec pinning.
  Fine for assistance clips; not a production screencast codec.
- **No recording indicator persistence.** A page reload silently ends
  the capture (chunks finalize only if stop() runs — a crash loses the
  tail; 1 s chunking bounds the loss).

## M7 (Android)

- **Controller cannot send actions or keydown text yet (host side done).**
  The host side is wired (57d2f46): `agent/session` routes
  `{"kind":"action"}` envelopes to the host executor (explicit error
  envelope when unsupported) and keydown events carry the optional §1
  `text` code point, which the Android pointer mapper prefers over the
  physical-code table. What remains is the controller side — the web
  client does not yet emit action envelopes or resolved code points, and
  hello has no capabilities field to advertise action support. M7
  finalization work.
- **No emulator/device run yet.** Correctness so far = unit tests (Go: 25 in
  `mobile/`, Kotlin: 12) + desktop CI + the android CI job building real APKs.
  The wizard's dispatchGesture self-test, IME commit, PackageInstaller
  confirm-dialog, and MediaProjection frame flow are coded against the
  documented APIs but unverified on hardware.
- **Offers need a live app process.** Without FCM/proprietary push, an offer
  can only be answered while the helper app's process is alive (host runs in
  the Application singleton). ADR-006 accepts this for M7; the wizard copy
  tells the owner to open the app first.
- **Capabilities are not advertised in hello.** The signaling `HelloPayload`
  has no capabilities field, so the server (and controller UI) cannot tell
  that this host is assisted-only, Android, or action-capable; the host
  declares `platform=android, mode=assisted` and nothing else. Server-side
  filtering is future work.
- **install-apk needs the APK transfer path.** `VerifyAPKFile` + the
  PackageInstaller session exist, but there is no controller→host APK
  transfer channel yet (chunked binary frames are sketched in the ADR);
  until then install-apk always answers `apk not transferred yet`.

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
