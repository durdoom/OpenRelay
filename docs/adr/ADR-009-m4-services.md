# ADR-009: M4 — terminal, files, audio, recording

Date: 2026-12-10
Status: accepted

## Context

M3 left OpenRelay with a complete hardened core: view + control of the
screen over a single WebRTC DataChannel ("or1"), password-gated sessions,
key-authenticated devices, TLS, an admin plane. M4 adds the four "real
work" services the original spec names — terminal, file transfer, system
audio, and session recording — on top of that core without disturbing the
M0–M3 security model.

Design forces:

- The controller is the WebRTC offerer and already creates the "or1"
  DataChannel; the host registers handlers on whatever channels appear.
- Everything M4 adds is strictly inside an established, password-gated
  session; nothing M4 does changes signaling, device keys, or the admin
  plane.
- The codebase is CGO-free (`CGO_ENABLED=0` everywhere, ADR-002) and
  Windows-only on the host; M4 must not break either property.
- The Android host (ADR-006) shares `agent/session`; anything M4 adds to
  the session core must stay platform-neutral so the Android shell can
  adopt services incrementally (install-apk explicitly waits for the
  M4a file-transfer channel).

Shipped as four increments, each with green CI: M4a files → M4b terminal
→ M4c audio → M4d recording.

## Decision

### 0. One service, one DataChannel

Each new service gets its own DataChannel, created by the controller:

| Label      | Carries | Ordered/reliable | Why |
| --- | --- | --- | --- |
| `or1`      | input events + §5 actions (text), JPEG frames (binary) | yes/yes | unchanged (ADR-004) |
| `or-files` | file control JSON (text) + file chunks (binary) | yes/yes | integrity over latency |
| `or-term`  | terminal bytes (binary both ways) + resize/ctrl JSON (text) | yes/yes | a terminal IS a reliable byte stream |
| `or-audio` | PCM frames (binary) | yes/yes (v1) | simple; unreliable/unordered upgrade path noted |

The host dispatches on `dc.Label()` in its existing `OnDataChannel`
handler; unknown labels are logged and ignored (forward compatibility —
an old host with a new controller degrades to today's behavior, never
errors). Every service inherits the session lifecycle: `closeLocked`
closes the peer connection, which closes the channels, which (via context
cancellation and process kill) stops capture, terminal, and audio. No
service can outlive its session.

Consent gating follows ADR-004's two tiers:

- **Control-grade** (managed mode, or assisted + explicit AllowInput
  consent): terminal and file transfer. Both write to/execute on the
  host; they must never be reachable on a view-only session.
- **Session-grade** (the projection grant itself): audio. It is an
  extension of "see the screen" — the host hears what the user hears —
  and is additionally visible: an on-screen notification appears on the
  host when audio streaming starts (Windows toast via the existing
  notification surface where available, log line always).

### 1. M4a — file transfer

- **Protocol** (on `or-files`): JSON control messages framed as text,
  payload chunks as binary.
  - Upload (controller → host): `{"kind":"file-offer","id","name","size","sha256"}`
    → host replies `{"kind":"file-accept","id"}` or
    `{"kind":"file-error","id","error"}`; controller streams 16 KiB
    binary chunks (same `frames.HeaderSize` layout is NOT reused — file
    chunks are bare payload, sequencing lives in the accept/complete
    handshake and the reliable ordered channel); host acks every 16
    chunks `{"kind":"file-progress","id","received"}`; when size bytes
    arrived, host hashes, compares, renames the temp file into place and
    replies `{"kind":"file-complete","id"}`.
  - Download (host → controller): same envelopes mirrored; the controller
    offers a download of `{"kind":"file-list"}` first.
- **Host storage policy** (the security-critical part): uploads land in
  one fixed directory — `<data>/Transfers` on the host (created on
  first use; the UI shows its path). Filenames are sanitized
  (path separators, `..`, control characters and reserved device names
  stripped; collision → `name (2).ext`, never overwrite). Size cap
  (default 2 GiB, config `max_transfer_mb`) enforced at offer time.
  sha256 is mandatory for both directions.
- **Download scope, v1**: the host offers files **only from the same
  Transfers directory** (the owner drops files there, the controller
  picks them up). Arbitrary-path reads are out of scope — that is a
  remote-access superpower M4 deliberately does not take; a "pick any
  file" flow would need a host-side native picker dialog (M6 stretch).
- `mobile` reuse: install-apk (ADR-006 §5) switches to this channel in
  the M7 finalization milestone; `VerifyAPKFile` already takes the
  verified file path.

### 2. M4b — terminal

- **Host**: one ConPTY (Windows PseudoConsole, `CreatePseudoConsole` via
  syscalls — no CGO, ~200 lines in `agent/term/`) running
  `powershell.exe -NoProfile` by default (config `term_shell` for
  cmd/other). stdin/stdout piped to `or-term`; JSON
  `{"kind":"resize","cols","rows"}` text frames resize the PseudoConsole.
  The process is killed on session close and on DC close — process
  lifetime == session lifetime, enforced by a `context`-driven Wait +
  Kill.
- **Consent**: control-grade, same check as input injection
  (`inputAllowed()`); a view-only session that opens `or-term` gets one
  explicit `{"kind":"term-denied","reason":"input-consent-required"}`
  and an empty channel.
- **Controller**: xterm.js (npm dependency, bundled by vite like the rest
  of the client) attached to `or-term`; the terminal panel appears next
  to the canvas only when the channel is open. Local echo is off (the
  PTY echoes); resize comes from the panel's dimensions.
- Audit: terminal open/close (and the shell's exit code when clean) is
  logged in the session-close line like input counters.

### 3. M4c — audio

- **Host capture**: WASAPI **loopback** on the default render endpoint —
  the system mix, exactly what the user hears — via pure-Go COM vtables
  (no CGO; the WASAPI/COM glue lives in `agent/audio/`, Windows-guarded
  at runtime like the input injector). 48 kHz float32 → converted to
  s16le **mono** (downmix), 20 ms frames (960 samples ≈ 1920 bytes).
- **Transport**: binary frames on `or-audio`, no codec in v1 —
  48 kHz × mono × s16le ≈ 768 kbps sustained, acceptable on the LAN and
  broadband WANs this tool targets. Opus (or a WebRTC audio track) is the
  named upgrade path; it is deferred because every pure-Go opus option
  today still pulls CGO or a vendored C tree.
- **Controller**: WebAudio `AudioContext` + a small ring buffer played
  through an `AudioWorklet`-fed gain node; mute toggle and the explicit
  "start audio" button (autoplay policies forbid sound before a user
  gesture anyway, which doubles as the per-session opt-in).
- Flow control: host drops frames when `or-audio`'s BufferedAmount
  exceeds ~2 s worth of audio (audio is best-effort even on a reliable
  channel — old samples are worthless).

### 4. M4d — recording

- **Controller-side only**: the canvas already renders the stream;
  `canvas.captureStream()` + `MediaRecorder` (webm/vp8 + optional opus
  when audio is on) produces a `.webm` the browser downloads. ~80 lines
  in the web client, zero host code, zero new trust surface (the
  recorder only sees what the controller already receives).
- A REC badge is displayed for the whole session while recording, and
  the recording toggles off (and finalizes the file) when the session
  ends. Host-side recording is out of scope — the host already audits
  sessions in its log; a hidden recorder on the relative's machine is
  exactly the kind of feature this project does not ship.

## Consequences

- The controller gains the remaining "real work" tools; a helper session
  becomes: see the screen, control it, open a terminal, hand over files,
  hear what's happening, and record the session for later.
- The Android host inherits M4a/M4b transport machinery for free
  (labels it does not implement are ignored); install-apk unblocks in
  M7 finalization via `or-files`.
- New sensitive surfaces and their mitigation: terminal = code execution
  (control-gated, audited); uploads = disk writes (one sanitized
  directory, no overwrite, size cap, audited); downloads = file reads
  (Transfers dir only); audio = privacy-adjacent (session grant, host-
  visible notification, controller opt-in); recording = controller-local
  with visible badge.
- Bandwidth budget grows by audio (≈768 kbps when enabled); JPEG stream
  and audio share the one peer connection — acceptable at v1 frame rates.

## Verification

Per increment (each with unit tests + live run + green CI):

- **M4a**: protocol unit tests (offer/accept/progress/complete, sha256
  mismatch, oversize, bad names, collision uniquify); live: transfer a
  10 MB file both directions through the real web UI, verify bytes.
- **M4b**: ConPTY unit tests (spawn, echo roundtrip, resize, kill);
  live: open terminal in browser, run `dir`, resize, close.
- **M4c**: audio unit tests (downmix, frame sizing, drop-on-backlog);
  live: play music on the host, hear it in the browser.
- **M4d**: live: record 10 s, replay the webm.
