# ADR-004: M2 input control (mouse & keyboard injection)

Date: 2026-12-10
Status: Accepted
Replaces: none
Superseded by: (future) per-session capability tokens in M3

## Context

M1 shipped a view-only path (ADR-003): the agent streams JPEG frames over a
WebRTC DataChannel named "or1", gated by a pairing PIN. M2 adds what a remote
desktop is actually for: the controller's mouse and keyboard must reach the
host.

Constraints carried from ADR-002 and the M1 review:

- Single static binary, no CGO.
- Input control is a privilege escalation over viewing; it needs explicit,
  auditable authorization distinct from "can watch".
- Devices have a mode: **managed** (owner's headless/server machines) and
  **assisted** (a person may be sitting at the host). Covert control of an
  assisted host is forbidden by the product rules.
- M1's PIN is the only shared secret until M3 lands device keys + argon2id.

## Decision

### Transport — text JSON on the same DataChannel

Input events travel controller → host as **text frames** on the "or1"
DataChannel; media stays binary. pion (and browsers) expose the distinction
directly (`DataChannelMessage.IsString` / `event.data` type), so no new
channel, label, or signaling relay is needed, and the two directions never
share a parser. The server is not involved: media-channel traffic is opaque
to it (ADR-001).

Event shape (JSON, one per text frame):

```json
{"kind":"mousemove","x":0.5,"y":0.25}
{"kind":"mousedown","button":0}
{"kind":"mouseup","button":1}
{"kind":"wheel","dy":-120,"dx":0}
{"kind":"keydown","key":"KeyA"}
{"kind":"keyup","key":"KeyA"}
```

- `x`,`y` are normalized 0..1 over the captured (primary) display, matching
  the frame coordinate space exactly; the host scales to pixels. Nothing
  breaks when resolutions differ on either side.
- `button` follows the browser convention: 0 left, 1 middle, 2 right.
- `key` is the browser `KeyboardEvent.code` (physical key), mapped to
  Windows virtual-key codes host-side; the table lives in `agent/input/vk.go`
  and is unit-tested.
- Malformed, unknown, or out-of-range events are counted and dropped; they
  never kill the session.

### Injection — user32 SendInput via syscall, no CGO

Windows hosts use `user32!SendInput` through `syscall.NewLazyDLL` (pure Go,
`unsafe.Pointer` for the call only). The 40-byte `INPUT` layout (x64/arm64)
is packed by hand with `binary.LittleEndian` writes; no `unsafe` struct
mapping. Mice use absolute normalized coordinates (`MOUSEEVENTF_ABSOLUTE`,
primary-monitor space — the same space M1 captures); wheel deltas are
negated (browser scrolls down with positive `deltaY`, Windows wheel-forward
is positive); keys carry VK codes with the extended-key flag where required
(arrows, right modifiers, Ins/Del block, numpad, context menu).

Other platforms report "not implemented" from `input.NewInjector` (nil), and
input stays disabled host-side regardless of flags. That is honest M2 scope:
Windows is the platform the project is actually exercised on.

Other platforms report "not implemented" from `input.NewInjector` (nil), and
input stays disabled host-side regardless of flags. That is honest M2 scope:
Windows is the platform the project is actually exercised on.

### Keyboard characters — text on keydown, VK for the rest (2026-12-14)

The original keyboard path forwarded `KeyboardEvent.code` and re-mapped it to
VK codes on the host, so typing followed the HOST's active layout: a
controller in EN typing into a RU-layout host produced Cyrillic. The
controller now also sends the resolved character (`text`, the ADR-006 §1
keydown-with-code-point field the Android host already used) on keydown when
it is a single printable character without Ctrl/Alt/Meta. The Windows
injector types it through `KEYEVENTF_UNICODE` (VK_PACKET): the exact code
point lands in the focused app regardless of the host layout — Cyrillic,
accents, CJK past the clipboard, any Unicode. Down+up go in one SendInput
call (UTF-16 units, surrogate pairs included) so concurrent injections
cannot interleave.

Gating:

- Ctrl or Alt down (checked host-side via `GetAsyncKeyState`, and never sent
  web-side) keeps the keystroke on the VK path — shortcuts must stay
  physical keys (Ctrl+S, Alt+Tab).
- Dead keys and IME composition are skipped web-side: the composed character
  arrives as its own keydown text, and forwarding the dead key itself would
  arm the host's dead key too (double accent).
- Held VK keys auto-repeat on the host OS; character repeats are forwarded
  per keydown, because a Unicode injection has no held key to repeat.
- Shift is irrelevant on the text path (the character already carries its
  case); its VK still flows for held-modifier semantics of other keys.

Known gaps: AltGr characters (Ctrl+Alt on European layouts) fall back to the
physical-key path, so they follow the host layout; a legacy agent ignores
`text` and falls back to the same behavior as before (old web → new host and
new web → old host both degrade to the pre-existing VK mapping).

### Authorization — mode + explicit flag, audit logged

The agent decides input enablement **locally** (the host is the thing being
protected; enforcement lives next to the asset):

| Agent mode | Input control |
| --- | --- |
| `-mode managed` | enabled for PIN-valid sessions |
| `-mode assisted` (default) | disabled unless `-allow-input` is also given |

`-allow-input` on an assisted host is the operator's explicit, informed
consent at the console. A visible in-session indicator (banner "CONTROL" in
the controller UI) and the Warn-level audit line on the host are the M2
stand-in for a proper host-side consent prompt; a tray/notification consent
flow is future work (tracked in RISKS).

The mode is also reported in `hello` (`mode` field), stored by the server,
and shown in `/api/devices` and the device list, so the controller can
disable its control toggle for assisted hosts before sending anything.

Audit trail (host log, JSON): `input control enabled` (Warn) at DataChannel
open of an input-enabled session, and `input events=N` in the session-close
log line. Every keystroke is *not* logged — that would be a keylogger.

## Consequences

- The controller UI must treat control as opt-in per session (toggle,
  default off) — implemented in the same change.
- The PIN now guards typing into the host, not just watching. This is called
  out in SECURITY.md; M3's per-device credentials shrink that exposure.
- `x`,`y` normalization means multi-monitor and DPI scaling need no protocol
  change later; only the host-side mapping widens (virtual-desktop flags).
- Non-Windows injection has a visible TODO surface: `input.NewInjector`
  returning nil keeps the UI honest ("control unavailable") instead of
  failing at SendInput time.
