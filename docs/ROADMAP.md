# OpenRelay Development Roadmap

Last updated: 2026-12-15 (multi-monitor: per-offer display capture, selector chips + mid-session switch with input remap, DPI-space split Windows-side; first-run admin setup wizard + password login + docker packaging; admin active-session panel + session kick; controller auto-reconnect; files+term+audio over relay tunnel complete, ADR-010 amendment 3; deploy verifies device online; docs/HUB.md: ports, TLS/NPM, flags, troubleshooting).

This file is the working backlog. Items move to ADRs when a design
decision is made, and to commits when shipped. Sizes: S (< day), M
(days), L (a week or more).

## Baselines (measured, 2026-12-12)

Local host (TEST-LOCAL, p2p and relay): 73 KB/frame average on a busy
desktop (down from 330 KB before the adaptive stream), 15 fps target,
input-to-cursor-overlay round trip ~330 ms.

Lenovo-7840HS over the VPN (Keenetic tunnel, isolated from the LAN —
the motivating ADR-010 case), relay transport:

- p2p → fallback choreography works end to end: p2p offer, 3.5 s ICE
  window, "p2p failed — retrying through the hub relay…", streaming at
  t+4 s. Click → first frame 6.8 s total.
- Forced relay: first frame in 2.3 s.
- Static desktop: ~1.4 fps (forced keyframes every 2 s), ~0.2 MB/s —
  the static-frame skip pays off exactly as designed.
- Input (mouse) round trip: median ~730 ms — dominated by something
  unprofiled yet (VPN RTT? capture tick on the 2880×1800 panel? input
  path queueing?). One move of six produced no overlay update — to
  investigate. This is the number the performance track must crush.
- Follow-up profiling (same evening): the Lenovo GDI capture tick runs
  ~700 ms (~1.4 fps effective) — the cursor echo and the keyframe
  cadence both ride that tick, which explains most of the input round
  trip; VPN RTT is the remainder. A static desktop with slow ticks
  also stretched the tick-counted keyframe interval from 2 s to ~21 s
  — fixed by a wall-clock keyframe floor (2 s). The DXGI item below is
  the real cure for the tick rate.
- [x] **Reactive pacing** (shipped, 81debbb): the capture loop wakes on
  injected input (immediate reaction frame), keeps 150 ms burst
  cadence while the screen visibly changes (menu animations follow),
  then settles back to idle pacing. Local click→frame E2E: 18–81 ms.
  On a slow-capture host the remaining reaction cost is one GDI
  capture itself — DXGI is still the structural fix.

## Now: verification and hygiene

- [ ] **CI**: GitHub Actions matrix (go vet/test/race, golangci-lint,
  web tsc+build) — quota returns Dec 31; make the first push after that
  visibly green. Add goreleaser dry-run. Size: S.
- [ ] **gofmt hygiene**: format or relocate the `.smoke` probes so
  `gofmt -l` output is empty. Size: S.
- [ ] **Release v0.1**: tag, goreleaser artifacts (server + 6 agent
  targets), checksums. Size: S after CI.
- [x] **Hub relay integration test over real WebSocket pair**: offer
  forwarding verbatim with `from` set, binary relay frames (protocol 2)
  end to end, peer-offline error with the `To` correlation. Shipped
  with the binary framing track (`TestWSBinaryRelayEndToEnd`,
  `TestWSSignalingEndToEnd`). Size: S.

## Quick wins (S, each < a day)

- [x] **Keyframe on demand** (shipped): a `{"kind":"keyframe"}` text
  envelope (p2p or1 / relay — no input consent needed, outside the
  audit counters) reaches the session encoder; `Encoder.RequestKeyframe`
  is consumed at Encode entry so the static-skip decision can't be a
  tick late. The controller asks on reassembler resync (1.5 s throttle)
  and once 600 ms after open if no frame arrived (join mid-stream).
  Plus a 2 s wall-clock keyframe floor in the encoder.
- [x] **Stream HUD** (shipped): toolbar toggle; overlay shows transport,
  rolling fps/bandwidth, input round trip (last + median of 10), frame
  totals. Input envelopes carry a monotonic send timestamp (`ts`); the
  host echoes the newest one in the next cursor envelope — an honest
  round trip with no extra traffic. Old peers degrade gracefully
  (no echo → "awaiting input echo").
- [x] **Clipboard sync** (shipped): Paste and Copy buttons, control-
  grade. Browser→host and host→browser text over the existing reply
  path (or1 / relay envelope); new `agent/clipboard` package talks to
  Win32 via syscalls with no CGO and no unsafe result conversions
  (text moves inside Win32: lstrlenW/lstrcpyW for reads, GlobalAlloc +
  GlobalLock for writes). 512 KiB cap, clipboard-error replies,
  browser-side fallbacks for insecure contexts (prompt / copyable
  banner).
- [x] **Admin: active sessions panel** — the hub infers the current
  session per device from routing taps (offer starts it; bye,
  host session-ended or disconnect clears it; relayed media fills the
  byte counter), the devices table shows a live badge (transport,
  start time) and an "End session" action: a ctrl kick-session to the
  agent ends the view session — the viewer gets the standard
  session-ended notice with the reason and the agent stays connected.
  Device kick remains the revocation flow (drops the whole
  connection). Size: M.
- [x] **Preview thumbnails** in the device list: agent serves a tiny
  JPEG (240 px, q40) on request, polled only while the list is open;
  privacy toggle per device (hub-side per-device switch in the row
  menu, agent-side `-previews` flag as the hard kill switch; one
  in-flight request per device, 1 s client-side rate limit, no-store
  responses). Size: M.
- [x] **Controller access: admin-minted token replaces the device
  password** (ADR-012, owner decision — the per-device password was
  inconvenient): one admin TOTP code per browser exchanges for a
  30-day token (`POST /api/controller-auth`); the controller hello
  carries it and the hub rejects tokenless controller hellos before
  registration. The agent verifies no password anymore — argon2id
  device passwords, password.json and the passcred package are
  removed; offers from old cached bundles (with a password) are still
  accepted. Sessions to not-yet-updated agents fail with
  `bad-password` until the agent auto-updates (ADR-011).
- [x] **Fleet install path**: the hub serves `/install.ps1` — an
  idempotent Windows installer (download from `/dl`, service, firewall,
  start; exits 0 when already installed) usable as a GPO startup
  script, a WinRM remote command, or a local one-liner; deploy dialog
  has a GPO/fleet tab; docs/DEPLOY.md walks through GPO, WinRM
  prerequisites and assisted hosts.
- [x] **Session lifetime limits** (ADR-013): agent-side opt-in
  `-max-session-min` (hard cap) and `-idle-min` (no controller
  input/actions — a passive viewer IS idle); the controller gets one
  `session-ended` ctrl event (max-duration/idle) before teardown; web
  stops cleanly with the reason. Default off; idle counts
  controller-to-host activity, not attention.
- [x] **Remote deploy from the admin UI** (ADR-014, owner ask — "winrm
  off? turn it on with the admin creds"): `POST /admin/api/deploy`
  installs the agent over WinRM (the hub drives the target through its
  own PowerShell client); on WinRM-less targets it first enables WinRM
  via WMI/DCOM (`Invoke-CimMethod` → `Enable-PSRemoting`) and retries.
  Credentials are transient (never stored/logged/audited); the install
  runs the same idempotent `/install.ps1` with the advertised hub URL
  baked in (domain or LAN IP, never loopback); audit row `device.deploy`.
  Windows hub required (the runner and bootstrap shell out to
  powershell.exe); live-tested end to end on a workgroup host. The
  deploy's last step now waits for the agent to actually register with
  the hub (45 s budget): a service that runs but never registers is
  reported as a failure, not a success — that silence masked a real
  supervisor bug once (fixed in the same pass: spawn failures are
  logged, an unrunnable sidecar self-heals).
- [x] **Single admin entry** (ADR-015, owner ask — "login → admin
  console → View → session, no second code"): the admin session mints
  the view token silently (`GET /admin/api/controller-token`), the
  controller app skips the TOTP form when the browser holds it, and the
  admin View button deep-links `/?device=<id>` straight into the
  session UI (HUD, control, files, terminal, audio, REC).
- [ ] ~~**Pairing code**~~ — superseded by the controller token
  (ADR-012): there is no per-device secret left to bootstrap.
- [x] **Firewall rule installer** for the hub port: idempotent netsh
  rule (delete+add, port in the rule name so a listen-address change
  replaces cleanly) via the one-shot `-install-firewall` server flag
  (scriptable from GPO/WinRM/elevated shells) or the admin panel's
  "Firewall rule…" button (`POST /admin/api/firewall`, audited). Size: S.
- [x] **Controller auto-reconnect**: on a signaling drop (or an offer
  that never opens) the controller rebuilds the connection and
  re-offers with the transport that was live — a relay session goes
  straight back through the hub — retrying with a capped backoff while
  the tab is open, so a hub restart, network blip or offline device
  resumes by itself. Expired tokens still surface the access form;
  host-ended sessions stop cleanly; the local recorder spans
  reconnects so an in-progress clip survives. Size: M.
- [x] **Docker deployment + first-run admin setup** (owner ask —
  "installer for Linux in docker; after the container is up I open the
  host address and land in a first-run admin to create login/password
  and add 2FA"): the admin gate follows the data dir's state — a fresh
  dir gets a web **setup wizard** at `/admin/` (account + argon2id
  password + TOTP enrollment with a QR, confirmed by a first code; runs
  exactly once, closes forever after), old data dirs keep the
  code-only login, and a fresh hub locks every auth surface (admin,
  controller tokens, controller-auth) until the setup completes.
  Packaging: multi-stage Dockerfile (pure-Go static build, agents
  embedded via gen-dist in-image, non-root UID 1000, `/data` volume),
  compose file, docs/DOCKER.md walkthrough (setup, TLS, backups,
  upgrades), README admin-plane section rewritten. Wizard proven
  end-to-end in a real browser (fresh dir → account → QR → confirm →
  app → password re-login). Size: M.
- [x] **Session targeting** for terminal servers and RDP-locked hosts
  (shipped, 44c6901 + a5fbc8b + f63ec99): the hello advertises the
  host's interactive login sessions (who is logged on where, Windows
  WTS enumeration), the admin device list and the controller device
  list expose them, and the viewer offers "View" with a session
  picker — an offer carries a login-session id, and the agent streams
  THAT session's desktop instead of always the console. Mechanism:
  the console agent asks the service (SYSTEM) over a fixed-name RPC
  pipe to spawn a capture helper inside the target session — caller
  verified by PID-to-image, session token via WTSQueryUserToken,
  raised to high integrity + UIAccess, CreateProcessAsUser with
  `-capture-worker`, wired back over a GUID-named pipe (SDDL
  SYSTEM+Users); the helper captures/encodes in its own session and
  pumps frames to the parent, which stays the transport (shared
  publish path, policy/input forwarded down the pipe). Helper
  lifetime is the view session (EOF exits). Fixes the "I'm connected
  by RDP but the viewer shows the locked console" class of confusion
  and opens real terminal-server support. v1 bounds kept: the session
  is fixed at offer time (no mid-session switch to another session —
  display switches within the session work), preview thumbnails and
  audio stay console-side (or-audio answers denied in foreign
  sessions), file transfer and the terminal stay child-process wide.
  Security note: mutual trust between local users is assumed — the
  spawn RPC restricts callers to the agent image, but the GUID-pipe
  handshake grants BUILTIN\Users, so hosts with mutually distrusted
  interactive users are out of scope for v1 (see DEPLOY.md). Size: M.

## Performance track (the biggest wins live here)

- [x] **DXGI Desktop Duplication capture** (shipped, 33a2ba1, Windows,
  pure syscalls / COM vtables — no cgo, cross-build intact):
  `AcquireNextFrame` + staging `Map` replace the GDI BitBlt tick; a
  static desktop costs one timeout and reuses the cached frame, cursor
  movement alone still ships. GDI remains the fallback (RDP, session 0,
  secure desktop recreates lazily). Measured: click-to-frame 12–36 ms
  over hub relay on the local host; the ~600 ms GDI tick on the 200%
  laptop is gone. Dirty-rect and pointer-shape plumbing remains for the
  tile-delta item below.
- [x] **Tile-based delta encoding**: split the frame into 32×32-px
  tiles, hash each, ship only dirty tiles with a compact header; the
  browser composites onto a persistent canvas. Pairs naturally with
  DXGI dirty rects (and works over GDI hashes too). Shipped behind a
  controller capability flag ({"kind":"proto","tiles":1}); keyframes
  stay plain JPEGs, so old clients keep full frames. Measured: a
  small-region churn workload drops from ~1.8 MB/32 frames (full
  JPEGs) to ~200 KB (ORT1 deltas) — ~9× overall, ~19× on the steady
  state; no visual tearing, cursor overlay unaffected. Size: L.
  Acceptance: ≥5× traffic reduction on a typing-only workload, no
  visual tearing beyond today's.
- [x] **Input path profiling + tuning**: the round trip is instrumented
  per leg in the stream HUD — client-measured input RTT (echoed
  envelope timestamp, last + median), and an agent perf envelope every
  ~2 s carrying capture ms, encode ms, input→frame ms (newest injection
  inside the window), window fps, and dropped frames. Measured on the
  LAN test host: input RTT 7 ms (med 17), capture 2 ms, encode 13 ms,
  input→frame 16 ms at ~17 fps host-side. Remaining latency on remote
  links is network flight time; the tuning hooks (wake-on-input,
  fast-follow pacing) shipped earlier. Size: M.
- [x] **Binary relay framing**: raw chunk bytes in binary WS frames
  (protocol 2, negotiated via the hello `proto` field). The hub reads
  the destination from the 18-byte header, forwards the payload
  verbatim to a v2 receiver with the header rewritten to the sender's
  id, and wraps it in the classic base64 envelope for v1 receivers —
  old agents and browsers keep working unchanged. Saves the ~33%
  base64 overhead plus JSON encode/decode at the hub and both peers on
  the video path. Size: M.
- [x] **Adaptive fps ladder**: the capture loop paces motion by
  payload: tile deltas fast-follow, full frames keep the 150 ms
  bandwidth-guard cadence, and a congestion probe (the sink's
  `bufferedAmount` vs half the limit) lifts the interval to 250 ms —
  fps steps down before quality does, and slow-fps configs get a
  motion boost instead of being pinned to their idle cadence.
  Configured fps stays the ceiling for cheap frames. Size: M.
- [x] **Keyframe rate on loss**: keyframe requests piling up (two in
  ten seconds) mean the link drops frames — the agent flags a loss
  burst and the encoder's wall-clock keyframe floor drops from 2 s to
  500 ms for ten seconds, so a static desktop re-keys through loss
  instead of recovering per-frame by request round-trip. The client
  sends its reassembler resync count in the request
  (`{"kind":"keyframe","resyncs":N}`) for observability. Size: S.

## Platform and parity

- [x] **Multi-monitor** (single-active-display): the offer names the
  display to capture (`payload.display`, 0 = primary, the historical
  default); the answer advertises the host's monitors (`displays[]`)
  and echoes the one captured; the toolbar renders one chip per display
  (hidden for single-display hosts) and mid-session switches ride a
  view-level `{"kind":"switch-display","display":N}` request — no
  Control toggle involved — confirmed by an authoritative "display"
  ctrl event (or "no-display" denial for a stale selector). The host
  remaps mouse-move fractions from the shown display into the
  virtual-desktop injection space (identity on single-display rigs);
  a switch invalidates the encoder so the next frame is a full keyframe
  and the canvas resizes itself. The agent declares per-monitor DPI
  awareness at startup, so monitor enumeration, cursor position and
  capture bounds share physical pixels on scaled rigs (without it
  Windows reports a DPI-virtualized desktop and the display selector
  shows the wrong aspect); a strict DXGI-output↔capture-bounds match
  guards the duplication fast path, with GDI fallback when they
  disagree. Union-of-displays capture remains open for a future track.
  Size: M/L.
- [x] **Files, terminal, audio over relay** (deferred by ADR-010,
  amendment 3): side-channel tunnel over the signaling path so a VPN
  session reaches feature parity. Control JSON rides chan-tagged relay
  envelopes, bulk chunks chan-flagged binary frames (flags=1, payload
  `[tag][bytes]`); the controller binds the panels to VirtualChan
  objects that mimic the DataChannel surface, so files.ts / term.ts /
  audio.ts stay transport-agnostic. Terminal and audio handlers start
  on the tunnel's chan-open marker and stop on chan-close; denials
  (unsupported host, consent) surface in the panel as before. Live E2E
  on the forced relay rig: files list/download/upload (digest and
  byte-identical checks), a real shell echoing a marker through the
  tunnel, audio chan-open→denial round trip. Size: L.
- [x] **Keyboard quality pass**: printable keydowns travel as the
  resolved character (`text`, the ADR-006 §1 field) and the Windows
  injector types them via KEYEVENTF_UNICODE — the host types what the
  controller's layout produced (Cyrillic, accents, any code point),
  not a re-mapped physical key. Ctrl/Alt keep the VK path (shortcuts),
  dead keys and IME composition are skipped web-side so the composed
  character lands without a double accent, character repeats are
  forwarded (a Unicode injection has no held key to auto-repeat).
  Known gaps (ADR-004): AltGr characters follow the host layout; old
  agents ignore `text` and degrade to the previous behavior. Size: M.
- [x] **Agent auto-update** (ADR-011): gen-dist stamps the git hash as
  the version and writes `manifest.json` (per-file sha256); the hub
  serves it at `/dl/manifest.json`; the agent polls (first check 2-5
  min, then hourly), downloads and digest-verifies its platform
  artifact, and self-replaces. Windows service: the child stages
  `agent.exe.new` and exits, the supervisor swaps the sidecar and
  respawns; unix: atomic rename + service-manager restart. Unmanaged
  Windows runs only report the available update. Removes the manual
  4-command upgrade (the Lenovo dance).
- [x] **Wake-on-LAN** from the device list: the agent advertises its
  primary interface MAC in hello (`wol_mac`, optional — old agents keep
  working), the hub stores it on registration, and the admin plane gets
  `POST /admin/api/devices/{id}/wake` (TOTP-gated, audit-logged
  `device.wake`) broadcasting the magic packet on the hub's LAN. The
  admin UI adds a Wake action for offline devices with a recorded MAC.
  Covers the classic "wake the home PC from outside, then remote into
  it" flow; hosts on other LANs (routed VPN) need their router to
  forward WoL — out of scope. Size: S/M.
- [ ] **Android client**: evaluate the existing `mobile/` package —
  WebRTC (p2p) is straightforward with Google's stack; relay-only is
  trivial (plain WebSocket). Decide after the desktop core stabilizes.
  Size: L.

## Security and operations

- [x] **Session audit page**: the agent reports each finished session
  (controller, transport, started/ended, duration, relay bytes,
  input/action/transfer/term/audio counters) in a `report` envelope —
  a hub-consumed type gated by the welcome `reports` capability, so
  old hubs never see it and old agents simply never report. The hub
  clamps and identity-checks (reporter must vouch for itself), then
  persists to the `sessions` table (migration v4). Admin plane gains
  `GET /admin/api/sessions?device=&limit=` and a Sessions section
  (device filter, names resolved client-side). Known limits: p2p media
  bypasses the relay, so `bytes_tx` is relay-only (-1 = unknown); the
  report is best-effort — a dead signaling connection at session close
  loses that row; pre-report agents produce no rows. Size: M.
- [x] **~~TOTP 2FA~~ for view sessions** — rejected by owner decision
  (2026-12-14): TOTP is the admin-plane factor (ADR-008, where all
  hosts are visible); devices keep the single argon2id device password
  (ADR-005) and no per-device second factor. Adding one would mean
  typing a code on every PC for every viewer — the owner explicitly
  does not want that. Size: M → won't do.
- [x] **Session lifetime limits** (ADR-013, shipped — see the quick
  wins entry above): max duration / idle timeout, agent-side, with a
  `ctrl` notice before teardown.
- [ ] **mDNS discovery** (`_openrelay._tcp`) for zero-config LAN
  onboarding of controllers. Size: M.

## Quality

- [ ] **Web unit tests (vitest)**: `ActiveSession.onMediaChunk` (would
  have caught the Uint8Array bug), `FrameReassembler` edge cases
  (chunk loss, resync, interleaved channels), fallback-timer logic.
  Size: M.
- [ ] **Load test**: N hosts × M controllers through one hub, envelope
  forwarding bench, relay fan-out; publish numbers. Size: M.
- [x] **Docs pass**: hub listeners/ports + TLS (native Let's Encrypt and
  reverse-proxy caveats) + server/agent flags + troubleshooting (spawn
  failures, capture WARNs, lockout recovery) in docs/HUB.md; the
  deployment/installation half lives in docs/DEPLOY.md. Size: S.

## Parking lot (ideas without a slot yet)

- Region capture / "share a window" mode.
- Remote audio capture on the host side (mic forwarding) — privacy-
  sensitive, behind explicit consent.
- Per-device bandwidth caps enforced by the hub.
- Plugin-friendly control hooks (webhook on session start/end).
- Multi-hub mesh for site-to-site topologies.
