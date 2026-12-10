# OpenRelay Android host (M7, ADR-006)

A thin Kotlin shell around the gomobile-shared Go core (`openrelay/mobile`).
The Go core owns signaling, session, capture encoding, input mapping, and
the actions API; Kotlin only provides the platform seams:

| Seam | Go side | Kotlin side |
| --- | --- | --- |
| Capture | `Host.Frame` (RGBA_8888 + strides) | `ShareService` (MediaProjection → ImageReader) |
| Control | bound `Injector` interface | `ControlAccessibilityService` (dispatchGesture only) |
| Text | bound `Injector` text methods | `OpenRelayIme` (InputMethodService) |
| Actions | bound `ActionExecutor` interface | `ActionsExecutor` (intents, notifications, PackageInstaller) |
| Consent | `EventListener.OnShareRequested` + Grant/Deny | `ConsentActivity` + full-screen-intent prompt |

## Build

The Go core arrives as `app/libs/openrelay-mobile.aar` (never committed):

```bash
# prerequisites: Go 1.27+, Android SDK + NDK 27, JDK 17
go install golang.org/x/mobile/cmd/gomobile@latest
go install golang.org/x/mobile/cmd/gobind@latest
export ANDROID_HOME=...      # Android SDK
export ANDROID_NDK_HOME="$ANDROID_HOME/ndk/27.2.12479018"
# anet (pion) uses //go:linkname into net; Go 1.23+ blocks it by default:
export GOFLAGS=-ldflags=-checklinkname=0
gomobile init
gomobile bind -target=android/arm64 -androidapi 26 -javapkg=io.openrelay \
  -o app/libs/openrelay-mobile.aar openrelay/mobile
./gradlew :app:assembleDebug :app:assembleRelease :app:testDebugUnitTest
```

The generated Java bindings live in `io.openrelay.mobile.*` (gomobile
appends the Go package name to `-javapkg`).

## CI

`.github/workflows/ci.yml` runs the same bind + Gradle build on every push
and uploads both APKs as artifacts.

## Privacy properties (ADR-006 §1/§6)

- `ControlAccessibilityService` declares `canRetrieveWindowContent=false`;
  it can only dispatch gestures.
- `OpenRelayIme` has no keyboard UI; it commits text into the focused
  field only while remote control is active.
- Permissions are exactly: FOREGROUND_SERVICE,
  FOREGROUND_SERVICE_MEDIA_PROJECTION, POST_NOTIFICATIONS,
  REQUEST_INSTALL_PACKAGES, INTERNET.
- Every share requires an explicit Accept (or the big Share button) plus
  the per-share MediaProjection system dialog.
