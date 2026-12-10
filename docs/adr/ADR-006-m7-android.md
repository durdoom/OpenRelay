# ADR-006: M7 — Android host agent

Date: 2026-12-10
Status: accepted (lead-approved; implementation may proceed)

## Context

The roadmap now includes M7: a first-class Android host, motivated by the
project's core use case — assisting non-technical (elderly) relatives with
their phones. Android has no console-session equivalent to the desktop
agent: the same assistance features need different mechanisms, and the
platform forbids silent capture and hidden control outright. Any design
must respect that: MediaProjection capture with a visible foreground
service, AccessibilityService control that the user enables by hand, and
always-assisted sharing semantics.

This ADR must decide the signaling-client architecture before any code,
plus the foreground-service/notification design, the AccessibilityService
setup wizard, and the no-screen actions API.

## Decision

### 1. Architecture: gomobile-shared Go core + thin Kotlin shell

**Chosen: share the existing Go core via gomobile; Kotlin provides only
platform integration.**

Justification:

- The hard, security-critical ~80% already exists in Go and is proven on
  two shipped milestones: the signaling client (envelopes, reconnect with
  exponential backoff, device-key TOFU + challenge signing), argon2id
  password credentials, the session manager (offer/answer, DataChannel,
  frame chunking, input authorization + audit), and the frame/input
  protocols (ADR-001/003/004/005). Rebuilding these in Kotlin re-creates
  every security bug we already fixed, in a second language, forever
  (protocol drift). Sharing means Android inherits M3b/M3c/M4 hardening
  from the same code the desktop agents run.
- The transport stack (pion/webrtc: DTLS + SCTP DataChannel) is pure Go
  and runs unmodified under gomobile on android/arm64. Our media design is
  DataChannel-only JPEG (ADR-003); we do not need native libwebrtc's
  hardware RTP path, so a ~30 MB org.webrtc AAR would buy nothing but
  weight and a second WebRTC implementation to keep protocol-compatible.
- No proprietary or unknown-provenance dependencies: everything is our Go
  code plus pion (BSD/Apache) and the Android SDK (Apache-2.0).
- The platform surface — MediaProjection capture, AccessibilityService,
  IME, foreground service, notifications, setup wizard UI — is inherently
  Kotlin/Java regardless of the choice. gomobile confines the JNI glue to
  two narrow seams (below) instead of spreading a re-implemented protocol
  across two codebases.

Accepted costs: gomobile + NDK in the build (CI: `gomobile bind` before
`gradle`), debugging across the JNI seam, CPU JPEG encoding on the phone
(acceptable: desktop agents do the same on weaker cores; capped fps +
scale-down keep battery drain sane, and M4's hardware-encode work applies
to Android too via a Go encoder upgrade, not a Kotlin rewrite).

The two JNI seams, deliberately narrow:

1. **Capture (Kotlin → Go):** MediaProjection → `VirtualDisplay` into a
   `ImageReader` (RGBA_8888); each frame's buffer is handed to a gomobile
   -bound Go capture sink (`frame(x, y int, b []byte)`), which converts to
   the existing `capture.Frame` and feeds the unchanged session/frames
   pipeline. DPI/rotation handling: recreate the virtual display on
   `onConfigurationChanged`.
2. **Injection (Go → Kotlin):** the Go `input.Injector` interface
   (ADR-004) gets an Android implementation whose methods call a gomobile
   proxy object implemented in Kotlin. Mapping (documented for the
   controller UI):
   - `mousedown`+`mouseup` < 300 ms and < 12 px movement →
     `dispatchGesture(tap)`
   - `mousedown` > 500 ms in place → `longClick`
   - `mousemove` with button held → stroke between sampled points
     (`dispatchGesture(swipe)` on `mouseup`)
   - two-pointer mouse drag or explicit controller gesture → pinch
     (controller sends a `pinch` extension event; desktop mice rarely
     need it, touchpad users do)
   - `wheel` → scroll swipe (two-finger drag equivalent, direction from
     dy sign, ~120 px per notch)
   - `keydown` with a code point (Cyrillic/Unicode) → the OpenRelay IME
     commits the text; without the IME active, key events are answered
     with an explicit `control-note` ctrl event so the controller knows
     text injection is unavailable (never silently dropped)

### 2. Foreground service and notification (the session indicator)

- `ShareService` — a bound+started **foreground service** with
  `foregroundServiceType="mediaProjection"` (manifest; type enforcement
  starts at API 29, harmless below). Started via `startForegroundService`
  only after the user grants MediaProjection in the system dialog; the
  projection result intent is delivered to the service, which creates the
  VirtualDisplay and the Go session.
- While sharing, the service shows a **persistent notification** on a
  dedicated `screen_share` channel: title "OpenRelay is sharing your
  screen", a Stop action (PendingIntent → service self-command), and a
  tap-to-open-app content intent. The notification **is** the session
  indicator: it is never hidden, minimized, re-styled, or disabled while a
  session lives; stopping it stops the session. No covert mode exists in
  the app, and no accessibility-based capture workaround is implemented.
- Stop paths: the notification action, the in-app Stop button, the
  controller's `bye` (existing session teardown), or user swipe-away of
  the app's task with `stopWithTaskRemoved` handling — all funnel into one
  `stopSharing()` that releases the projection, closes the session, and
  calls `stopForeground(STOP_FOREGROUND_REMOVE)` + `stopSelf()`.

### 3. Control enablement: AccessibilityService + setup wizard

- `ControlAccessibilityService` (canonical class
  `AccessibilityService`, `canPerformGestures=true`) performs
  `dispatchGesture` injection; `OpenRelayIme` (`InputMethodService`)
  commits remote text. Both are **user-enabled in system settings only**:
  the app never auto-enables, never tries reflection or device-owner or
  hidden APIs, and both services declare no internet permission and
  cannot speak to the network at all (all I/O flows through the Go core
  in the app process via the gomobile seam).
- **Setup wizard** (in-app, plain language, large text; a deliverable of
  this milestone, not an afterthought — it is the hardest part for
  elderly users):
  1. *What this does* — one screen: "a helper will see your screen and
     can tap for you; you can always stop from the notification".
  2. *Turn on control* — status row per component (control service,
     keyboard). Deep links: `Settings.ACTION_ACCESSIBILITY_SETTINGS`
     (with our service pre-highlighted by name in the instruction text),
     then `Settings.ACTION_INPUT_METHOD_SETTINGS`; "Open settings"
     buttons walk the user there and back.
  3. *Test control now* — the app shows a big wiggle target; the user
     taps "Test", the service runs a local `dispatchGesture` that visibly
     wiggles the element (and the IME commits one character into a local
     field). If both move, the step turns green: **the user has seen
     control work before any remote session**.
  4. *Ready* — wizard state persisted; the home screen shows live
     per-component status (capture: system dialog per session; control:
     on/off; keyboard: on/off) and re-checks on every open. Any
     controller-side attempt at control while a component is off returns
     the same explicit `control-note` as above.

### 4. Android hosts are always assisted

No `-mode` flag exists on Android: the hello carries `mode=assisted`
always. Sharing starts **only** when the user taps "Share screen" in the
app (which triggers the MediaProjection dialog) or accepts an
incoming-request prompt (a full-screen/high-priority notification with
Accept / Decline, auto-expiring). The notification Stop action ends the
session instantly, mid-frame, regardless of controller state. The server
registry shows the device with platform `android` and an
`always-assisted` display hint (the existing assisted semantics already
gate input on `-allow-input`; on Android that flag is per-share: granting
the MediaProjection dialog IS the consent, and control additionally
requires the accessibility service to be on).

### 5. No-screen device-admin actions (work without sharing)

Actions ride the **same DataChannel as input events** (text JSON, ADR-004
style), only inside an established, password-gated session; they reuse
the session's input authorization and audit counters. Envelope:

```json
// controller → host
{"kind":"action","id":"<nonce>","action":"...","payload":{...}}
// host → controller
{"kind":"action-result","id":"<nonce>","ok":true,"error":"","payload":{...}}
```

| Action | Payload | Behavior |
| --- | --- | --- |
| `device-info` | — | replies `{battery_pct, charging, storage_free_mb, android_release, default_browser, default_dialer, default_sms}` |
| `open-intent` | `{"target":"url\\|app\\|settings","value":"..."}` | `url` → `ACTION_VIEW` (http/https only); `app` → launch intent for the package; `settings` → allowlisted deep intents only (wifi, bluetooth, display, apps, battery) so the owner can walk a confused user to the right screen |
| `show-notification` | `{"title","body"}` | local notification on the `owner_messages` channel; never silent-importance, no fullscreen intent |
| `install-apk` | APK bytes via the existing binary frame channel (new frame type `apk` + final manifest chunk `{sha256, size}`) | verify sha256 → save to cache → `PackageInstaller` session → the **system confirmation dialog** appears; the user confirms or cancels. The "install unknown apps" per-app setting is documented in the wizard and README (we cannot and will not bypass it) |

Every action request is audit-logged host-side (`action=<name> ok=…`)
alongside the existing input counters. The admin web device menu (M3c/M4
work) renders these as **separate capability entries**, and the hello
gains `capabilities:["screen","control","actions"]` (desktop hosts report
`["screen","control"]`) so the UI can hide unsupported actions. Server
and controller treat unknown capabilities/opaque actions as no-ops with a
logged warning — forward compatibility without version bumps.

### 6. Permissions (complete list; each justified)

| Permission | Why | Risk |
| --- | --- | --- |
| `FOREGROUND_SERVICE` + `FOREGROUND_SERVICE_MEDIA_PROJECTION` | required to run the share session indicator | none beyond projection itself |
| `POST_NOTIFICATIONS` (API 33+) | the session indicator and owner messages must be visible | none |
| `RECEIVE_BOOT_COMPLETED`? **No.** | the agent runs only when the user opens the app | — |
| Accessibility + IME | system-granted services (not runtime permissions) | guarded by the wizard |
| `REQUEST_INSTALL_PACKAGES` | the APK action's confirmation dialog flow | Play-policy sensitive but we distribute by APK; documented |
| Nothing else. No INTERNET in services, no contacts/location/storage | the Go core holds the socket; actions need none of these | minimal surface |

### 7. Distribution, CI, trust model

- Distribution: signed release APK on GitHub Releases; the in-app
  "Install on the phone" wizard (screenshots, step-by-step sideload flow).
  The signing keystore lives in a GitHub Actions secret — never in the
  repo. No Play Store requirement.
- CI: a new `android` job — JDK 17, `gomobile bind` (Go core AAR), then
  `gradle assembleDebug assembleRelease` + unit tests + upload of both
  APKs as artifacts, on every push. Emulator UI tests are **skipped for
  M7**; the gap is recorded in RISKS.md. Local CI parity: the job must
  pass on GitHub runners; local runs without the SDK are documented as
  CI-verified-only.
- Trust model unchanged: the server routes, the device decides. Pairing
  is identical to desktop — the same Ed25519 identity + TOFU +
  challenge/response and the same argon2id device password (all from the
  shared Go core). Android-specific STRIDE notes land in SECURITY.md and
  RISKS.md at milestone end: the accessibility service is the highest
  -value target on the phone (it can read screen content) — therefore it
  performs gestures only, reads nothing, has no network permission, and
  the wizard's "test control now" exists precisely so the user knows
  exactly what they enabled.

## Consequences

- One protocol, one security core, two platforms. Desktop M3b/M3c/M4
  hardening lands on Android for free; protocol changes never drift.
- New build surface: gomobile + NDK + gradle in CI (~+10 min). Accepted.
- The controller gains small extensions: `pinch` input event, `control-note`
  ctrl event, `action`/`action-result` envelopes, capability list — all
  additive, versioned by the existing envelope `v` if ever needed.
- Physical-device E2E is the milestone's real acceptance test (an elderly
  relative is the target user): the wizard flow must be validated on a
  real phone (2 Android versions if available) before M7 is declared
  done; emulator-only coverage is explicitly insufficient for the wizard.
- Later: the Android *controller* (M6 stretch) can reuse the same Go core
  in reverse; this ADR's seams are designed so that direction stays open.
