package mobile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strings"
)

// Action request/result envelopes (ADR-006 §5). They ride the media
// DataChannel as text JSON next to the input events (ADR-004 style) and
// reuse the session's input authorization and audit counters.
//
// The wire structs below carry the exact JSON shape; the exported
// ActionRequest/ActionResult types are the gomobile-bindable surface
// (plain string/bool fields only, raw JSON behind accessors).

type wireActionRequest struct {
	Kind    string          `json:"kind"`    // always "action"
	ID      string          `json:"id"`      // nonce echoed in the result
	Action  string          `json:"action"`  // action name (see table below)
	Payload json.RawMessage `json:"payload"` // action-specific, may be empty
}

type wireActionResult struct {
	Kind    string          `json:"kind"` // always "action-result"
	ID      string          `json:"id"`   // request id, "" if unparseable
	OK      bool            `json:"ok"`
	Error   string          `json:"error,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// ActionRequest is one parsed controller action request.
type ActionRequest struct {
	Kind   string // always "action"
	ID     string // nonce echoed in the result
	Action string // action name (device-info | open-intent | show-notification | install-apk)

	payload json.RawMessage
	raw     []byte
}

// ActionResult is the host's reply envelope.
type ActionResult struct {
	Kind  string // always "action-result"
	ID    string // request id, "" if unparseable
	OK    bool
	Error string // "" on success

	payload json.RawMessage
	raw     []byte
}

// PayloadJSON returns the request payload as a JSON string.
func (r *ActionRequest) PayloadJSON() string { return string(r.payload) }

// Wire returns the request bytes as received.
func (r *ActionRequest) Wire() []byte { return r.raw }

// PayloadJSON returns the result payload as a JSON string.
func (r *ActionResult) PayloadJSON() string { return string(r.payload) }

// Wire returns the result bytes as they should be sent.
func (r *ActionResult) Wire() []byte { return r.raw }

// Action names (ADR-006 §5).
const (
	ActionDeviceInfo       = "device-info"
	ActionOpenIntent       = "open-intent"
	ActionShowNotification = "show-notification"
	ActionInstallAPK       = "install-apk"
)

// Open-intent targets.
const (
	IntentTargetURL      = "url"
	IntentTargetApp      = "app"
	IntentTargetSettings = "settings"
)

// settingsTargets is the allowlisted Android settings deep intents
// (ADR-006 §5: wifi, bluetooth, display, apps, battery). The Kotlin
// executor maps each name to its Settings.ACTION_* constant.
var settingsTargets = map[string]bool{
	"wifi":      true,
	"bluetooth": true,
	"display":   true,
	"apps":      true,
	"battery":   true,
}

// Limits for owner-visible text (ADR-006 §5 show-notification).
const (
	maxTitleChars = 200
	maxBodyChars  = 2000
	maxIDChars    = 128
	maxAPKBytes   = 2 << 30 // 2 GiB
)

// packageRe matches Android package names for the open-intent app target.
var packageRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z][A-Za-z0-9_]*)+$`)

// OpenIntentPayload is the open-intent request payload.
type OpenIntentPayload struct {
	Target string `json:"target"` // url | app | settings
	Value  string `json:"value,omitempty"`
}

// ShowNotificationPayload is the show-notification request payload.
type ShowNotificationPayload struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// InstallManifestPayload is the final binary-frame manifest chunk for
// install-apk (ADR-006 §5): the APK bytes arrive via the binary frame
// channel, verified against this manifest before install.
type InstallManifestPayload struct {
	SHA256 string `json:"sha256"` // lowercase hex of the APK bytes
	Size   int64  `json:"size"`
}

// DeviceInfoResult is the device-info reply payload; the Kotlin executor
// fills it from platform APIs (BatteryManager, StatFs, PackageManager).
type DeviceInfoResult struct {
	BatteryPct     int32  `json:"battery_pct"`
	Charging       bool   `json:"charging"`
	StorageFreeMB  int64  `json:"storage_free_mb"`
	AndroidRelease string `json:"android_release"`
	DefaultBrowser string `json:"default_browser"`
	DefaultDialer  string `json:"default_dialer"`
	DefaultSMS     string `json:"default_sms"`
}

// ParseActionRequest decodes and structurally validates one action
// request. Payload semantics are checked by Validate.
func ParseActionRequest(data []byte) (*ActionRequest, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("empty action request")
	}
	var w wireActionRequest
	if err := json.Unmarshal(data, &w); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if w.Kind != "action" {
		return nil, fmt.Errorf("kind %q, want %q", w.Kind, "action")
	}
	if w.ID == "" || len(w.ID) > maxIDChars {
		return nil, fmt.Errorf("id must be 1..%d chars", maxIDChars)
	}
	return &ActionRequest{
		Kind:    w.Kind,
		ID:      w.ID,
		Action:  w.Action,
		payload: w.Payload,
		raw:     append([]byte(nil), data...),
	}, nil
}

// Validate checks the request against the §5 action table.
func (r *ActionRequest) Validate() error {
	switch r.Action {
	case ActionDeviceInfo:
		return nil // no payload
	case ActionOpenIntent:
		var p OpenIntentPayload
		if err := r.decodePayload(&p); err != nil {
			return err
		}
		return validateOpenIntent(p)
	case ActionShowNotification:
		var p ShowNotificationPayload
		if err := r.decodePayload(&p); err != nil {
			return err
		}
		return validateShowNotification(p)
	case ActionInstallAPK:
		var p InstallManifestPayload
		if err := r.decodePayload(&p); err != nil {
			return err
		}
		return validateInstallManifest(p)
	default:
		return fmt.Errorf("unknown action %q", r.Action)
	}
}

// decodePayload unmarshals the raw payload into dst.
func (r *ActionRequest) decodePayload(dst any) error {
	if len(r.payload) == 0 {
		return fmt.Errorf("missing payload")
	}
	if err := json.Unmarshal(r.payload, dst); err != nil {
		return fmt.Errorf("decode payload: %w", err)
	}
	return nil
}

// validateOpenIntent applies the §5 allowlists: http/https URLs only,
// sane package names, and the fixed settings target set.
func validateOpenIntent(p OpenIntentPayload) error {
	switch p.Target {
	case IntentTargetURL:
		u, err := url.Parse(p.Value)
		if err != nil {
			return fmt.Errorf("bad url: %w", err)
		}
		if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("url must be absolute http/https")
		}
		if u.User != nil {
			return fmt.Errorf("url must not carry credentials")
		}
		return nil
	case IntentTargetApp:
		if !packageRe.MatchString(p.Value) {
			return fmt.Errorf("value must be a package name")
		}
		return nil
	case IntentTargetSettings:
		if !settingsTargets[p.Value] {
			return fmt.Errorf("settings target must be one of: wifi, bluetooth, display, apps, battery")
		}
		return nil
	default:
		return fmt.Errorf("target must be url, app, or settings")
	}
}

// validateShowNotification enforces visible, bounded owner messages
// (never silent-importance, ADR-006 §5).
func validateShowNotification(p ShowNotificationPayload) error {
	if runes(p.Title) == 0 || runes(p.Title) > maxTitleChars {
		return fmt.Errorf("title must be 1..%d chars", maxTitleChars)
	}
	if runes(p.Body) == 0 || runes(p.Body) > maxBodyChars {
		return fmt.Errorf("body must be 1..%d chars", maxBodyChars)
	}
	return nil
}

// validateInstallManifest checks the APK manifest chunk shape.
func validateInstallManifest(p InstallManifestPayload) error {
	if len(p.SHA256) != 64 {
		return fmt.Errorf("sha256 must be 64 hex chars")
	}
	if _, err := hex.DecodeString(strings.ToLower(p.SHA256)); err != nil {
		return fmt.Errorf("sha256 must be hex: %w", err)
	}
	if p.Size <= 0 || p.Size > maxAPKBytes {
		return fmt.Errorf("size must be 1..%d bytes", maxAPKBytes)
	}
	return nil
}

func runes(s string) int { return len([]rune(s)) }

// ActionExecutor performs the platform side of the §5 actions.
// Implemented in Kotlin (intents, notifications, PackageInstaller,
// BatteryManager); Go has validated every argument before calling.
type ActionExecutor interface {
	// DeviceInfo fills the device-info reply payload.
	DeviceInfo() (*DeviceInfoResult, error)
	// OpenIntent launches a validated open-intent (url/app/settings).
	OpenIntent(target, value string) error
	// ShowNotification posts a validated owner message on the
	// owner_messages channel.
	ShowNotification(title, body string) error
	// InstallAPK starts a PackageInstaller session for the cached APK
	// file; the system confirmation dialog decides (ADR-006 §5).
	InstallAPK(apkPath string) error
}

// DispatchAction parses, validates, and executes one action request and
// returns the action-result JSON (ADR-006 §5). apkCachePath is the
// already-transferred and hash-verified APK file for install-apk
// requests ("" when none is available). Every attempt is audit-logged.
func DispatchAction(data []byte, apkCachePath string, ex ActionExecutor) []byte {
	return dispatchAction(data, apkCachePath, slog.Default(), ex)
}

// dispatchAction is DispatchAction with an injected logger.
func dispatchAction(data []byte, apkCachePath string, log *slog.Logger, ex ActionExecutor) []byte {
	res := executeAction(data, apkCachePath, log, ex)
	b, err := json.Marshal(res.wire())
	if err != nil {
		// Cannot happen with string/int fields; fail closed with a
		// minimal envelope.
		b = []byte(`{"kind":"action-result","id":"","ok":false,"error":"marshal failed"}`)
	}
	res.raw = b
	return res.raw
}

// wire converts the result to its wire shape.
func (r *ActionResult) wire() wireActionResult {
	return wireActionResult{
		Kind:    r.Kind,
		ID:      r.ID,
		OK:      r.OK,
		Error:   r.Error,
		Payload: r.payload,
	}
}

// executeAction runs the request and builds the result.
func executeAction(data []byte, apkCachePath string, log *slog.Logger, ex ActionExecutor) *ActionResult {
	res := &ActionResult{Kind: "action-result"}
	req, err := ParseActionRequest(data)
	if err != nil {
		log.Warn("device action rejected", "err", err)
		res.Error = err.Error()
		return res
	}
	res.ID = req.ID
	if err := req.Validate(); err != nil {
		log.Warn("device action rejected", "action", req.Action, "err", err)
		res.Error = err.Error()
		return res
	}
	if ex == nil {
		res.Error = "no action executor"
		return res
	}
	payload, err := runAction(req, apkCachePath, ex)
	res.payload = payload
	res.OK = err == nil
	if err != nil {
		res.Error = err.Error()
	}
	log.Info("device action", "action", req.Action, "id", req.ID, "ok", res.OK, "error", res.Error)
	return res
}

// runAction dispatches one validated request to the executor.
func runAction(req *ActionRequest, apkCachePath string, ex ActionExecutor) (json.RawMessage, error) {
	switch req.Action {
	case ActionDeviceInfo:
		info, err := ex.DeviceInfo()
		if err != nil {
			return nil, err
		}
		b, err := json.Marshal(info)
		if err != nil {
			return nil, fmt.Errorf("marshal device info: %w", err)
		}
		return b, nil
	case ActionOpenIntent:
		var p OpenIntentPayload
		if err := req.decodePayload(&p); err != nil {
			return nil, err
		}
		return nil, ex.OpenIntent(p.Target, p.Value)
	case ActionShowNotification:
		var p ShowNotificationPayload
		if err := req.decodePayload(&p); err != nil {
			return nil, err
		}
		return nil, ex.ShowNotification(p.Title, p.Body)
	case ActionInstallAPK:
		var p InstallManifestPayload
		if err := req.decodePayload(&p); err != nil {
			return nil, err
		}
		if apkCachePath == "" {
			return nil, fmt.Errorf("apk not transferred yet")
		}
		if err := VerifyAPKFile(apkCachePath, p.SHA256, p.Size); err != nil {
			return nil, err
		}
		return nil, ex.InstallAPK(apkCachePath)
	default:
		return nil, fmt.Errorf("unknown action %q", req.Action)
	}
}

// VerifyAPKFile checks a cached APK file against the §5 install manifest
// (sha256 + size) before the PackageInstaller session starts.
func VerifyAPKFile(path, sha256Hex string, size int64) error {
	manifest := InstallManifestPayload{SHA256: strings.ToLower(sha256Hex), Size: size}
	if err := validateInstallManifest(manifest); err != nil {
		return err
	}
	f, err := os.Open(path) // #nosec G304 -- path is host-local cache state
	if err != nil {
		return fmt.Errorf("open apk: %w", err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return fmt.Errorf("hash apk: %w", err)
	}
	if n != size {
		return fmt.Errorf("apk size %d, manifest says %d", n, size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != manifest.SHA256 {
		return fmt.Errorf("apk sha256 mismatch")
	}
	return nil
}
