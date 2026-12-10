package mobile

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sha256Sum hashes b and returns lowercase hex.
func sha256Sum(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}

// fakeExecutor records executor calls and can fail on demand.
type fakeExecutor struct {
	info    *DeviceInfoResult
	infoErr error
	err     error
	calls   []string
}

func (f *fakeExecutor) DeviceInfo() (*DeviceInfoResult, error) {
	f.calls = append(f.calls, "device-info")
	if f.infoErr != nil {
		return nil, f.infoErr
	}
	return f.info, nil
}

func (f *fakeExecutor) OpenIntent(target, value string) error {
	f.calls = append(f.calls, "open-intent:"+target+"="+value)
	return f.err
}

func (f *fakeExecutor) ShowNotification(title, body string) error {
	f.calls = append(f.calls, "show-notification:"+title+"="+body)
	return f.err
}

func (f *fakeExecutor) InstallAPK(path string) error {
	f.calls = append(f.calls, "install-apk:"+path)
	return f.err
}

func mustRequestJSON(t *testing.T, action, payload string) []byte {
	t.Helper()
	obj := map[string]any{"kind": "action", "id": "n-1", "action": action}
	if payload != "" {
		obj["payload"] = json.RawMessage(payload)
	}
	b, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func resultJSON(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("result not JSON: %v (%q)", err, data)
	}
	return m
}

func TestParseActionRequest(t *testing.T) {
	data := mustRequestJSON(t, "device-info", "")
	req, err := ParseActionRequest(data)
	if err != nil {
		t.Fatalf("ParseActionRequest: %v", err)
	}
	if req.Kind != "action" || req.ID != "n-1" || req.Action != ActionDeviceInfo {
		t.Fatalf("req = %+v", req)
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("Validate(device-info): %v", err)
	}
}

func TestParseActionRequestRejects(t *testing.T) {
	cases := map[string][]byte{
		"empty":           nil,
		"not json":        []byte("junk"),
		"wrong kind":      []byte(`{"kind":"input","id":"x","action":"device-info"}`),
		"missing id":      []byte(`{"kind":"action","action":"device-info"}`),
		"unknown action":  []byte(`{"kind":"action","id":"x","action":"reboot"}`),
		"missing payload": []byte(`{"kind":"action","id":"x","action":"open-intent"}`),
	}
	for name, data := range cases {
		req, err := ParseActionRequest(data)
		if req != nil && req.Validate() == nil {
			t.Fatalf("%s: accepted", name)
		}
		_ = err
	}
}

func TestValidateOpenIntent(t *testing.T) {
	ok := []OpenIntentPayload{
		{Target: "url", Value: "https://example.org/page?q=1"},
		{Target: "url", Value: "http://192.168.1.1"},
		{Target: "app", Value: "com.example.app"},
		{Target: "settings", Value: "wifi"},
		{Target: "settings", Value: "battery"},
	}
	for _, p := range ok {
		if err := validateOpenIntent(p); err != nil {
			t.Fatalf("validateOpenIntent(%+v): %v", p, err)
		}
	}
	bad := []OpenIntentPayload{
		{Target: "url", Value: "ftp://example.org"},
		{Target: "url", Value: "javascript:alert(1)"},
		{Target: "url", Value: "https://user:pw@example.org"},
		{Target: "url", Value: "file:///etc/passwd"},
		{Target: "url", Value: "https://"},
		{Target: "app", Value: "not a package"},
		{Target: "app", Value: "com..example"},
		{Target: "settings", Value: "location"},
		{Target: "settings", Value: ""},
		{Target: "unknown", Value: "x"},
		{Target: "", Value: "x"},
	}
	for _, p := range bad {
		if err := validateOpenIntent(p); err == nil {
			t.Fatalf("validateOpenIntent(%+v) accepted", p)
		}
	}
}

func TestValidateShowNotification(t *testing.T) {
	if err := validateShowNotification(ShowNotificationPayload{Title: "Hi", Body: "Lunch is ready"}); err != nil {
		t.Fatalf("valid notification rejected: %v", err)
	}
	if err := validateShowNotification(ShowNotificationPayload{Title: "", Body: "x"}); err == nil {
		t.Fatal("empty title accepted")
	}
	if err := validateShowNotification(ShowNotificationPayload{Title: strings.Repeat("ё", maxTitleChars+1), Body: "x"}); err == nil {
		t.Fatal("oversized title accepted")
	}
	if err := validateShowNotification(ShowNotificationPayload{Title: "t", Body: strings.Repeat("x", maxBodyChars+1)}); err == nil {
		t.Fatal("oversized body accepted")
	}
}

func TestValidateInstallManifest(t *testing.T) {
	sha := strings.Repeat("ab", 32)
	if err := validateInstallManifest(InstallManifestPayload{SHA256: sha, Size: 1024}); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
	if err := validateInstallManifest(InstallManifestPayload{SHA256: strings.ToUpper(sha), Size: 1024}); err != nil {
		t.Fatalf("uppercase hex rejected: %v", err)
	}
	if err := validateInstallManifest(InstallManifestPayload{SHA256: "zz", Size: 1024}); err == nil {
		t.Fatal("non-hex sha accepted")
	}
	if err := validateInstallManifest(InstallManifestPayload{SHA256: sha, Size: 0}); err == nil {
		t.Fatal("zero size accepted")
	}
	if err := validateInstallManifest(InstallManifestPayload{SHA256: sha, Size: maxAPKBytes + 1}); err == nil {
		t.Fatal("oversized apk accepted")
	}
}

func TestDispatchActionDeviceInfo(t *testing.T) {
	ex := &fakeExecutor{info: &DeviceInfoResult{
		BatteryPct: 88, Charging: true, StorageFreeMB: 2048,
		AndroidRelease: "15", DefaultBrowser: "org.mozilla.firefox",
		DefaultDialer: "com.google.android.dialer", DefaultSMS: "com.google.android.apps.messaging",
	}}
	out := DispatchAction(mustRequestJSON(t, "device-info", ""), "", ex)
	res := resultJSON(t, out)
	if res["kind"] != "action-result" || res["id"] != "n-1" || res["ok"] != true {
		t.Fatalf("res = %v", res)
	}
	b, _ := json.Marshal(res["payload"])
	var got DeviceInfoResult
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("payload not an object: %v (%v)", err, res["payload"])
	}
	if got.BatteryPct != 88 || !got.Charging || got.AndroidRelease != "15" {
		t.Fatalf("payload = %+v", got)
	}
	if len(ex.calls) != 1 || ex.calls[0] != "device-info" {
		t.Fatalf("calls = %v", ex.calls)
	}
}

func TestDispatchActionNotification(t *testing.T) {
	ex := &fakeExecutor{}
	data := mustRequestJSON(t, "show-notification", `{"title":"Напоминание","body":"Позвоните внучке"}`)
	out := DispatchAction(data, "", ex)
	res := resultJSON(t, out)
	if res["ok"] != true {
		t.Fatalf("res = %v", res)
	}
	if len(ex.calls) != 1 || !strings.HasPrefix(ex.calls[0], "show-notification:Напоминание=") {
		t.Fatalf("calls = %v", ex.calls)
	}
}

func TestDispatchActionExecutorError(t *testing.T) {
	ex := &fakeExecutor{err: fmt.Errorf("user canceled")}
	data := mustRequestJSON(t, "open-intent", `{"target":"settings","value":"wifi"}`)
	out := DispatchAction(data, "", ex)
	res := resultJSON(t, out)
	if res["ok"] != false {
		t.Fatalf("res = %v", res)
	}
	if res["error"] != "user canceled" {
		t.Fatalf("error = %v", res["error"])
	}
}

func TestDispatchActionValidationFailure(t *testing.T) {
	ex := &fakeExecutor{}
	data := mustRequestJSON(t, "open-intent", `{"target":"settings","value":"location"}`)
	out := DispatchAction(data, "", ex)
	res := resultJSON(t, out)
	if res["ok"] != false {
		t.Fatalf("res = %v", res)
	}
	if len(ex.calls) != 0 {
		t.Fatalf("executor called despite validation failure: %v", ex.calls)
	}
	if res["id"] != "n-1" {
		t.Fatalf("id not echoed: %v", res["id"])
	}
}

func TestDispatchActionGarbageStillAnswers(t *testing.T) {
	ex := &fakeExecutor{}
	out := DispatchAction([]byte("not json at all"), "", ex)
	res := resultJSON(t, out)
	if res["ok"] != false || res["id"] != "" {
		t.Fatalf("res = %v", res)
	}
}

func TestDispatchActionInstallAPK(t *testing.T) {
	dir := t.TempDir()
	apk := filepath.Join(dir, "app.apk")
	content := []byte("fake apk bytes")
	if err := os.WriteFile(apk, content, 0o600); err != nil {
		t.Fatal(err)
	}
	sha := fmt.Sprintf("%x", sha256Sum(content))
	ex := &fakeExecutor{}
	data := mustRequestJSON(t, "install-apk", fmt.Sprintf(`{"sha256":%q,"size":%d}`, sha, len(content)))
	out := DispatchAction(data, apk, ex)
	res := resultJSON(t, out)
	if res["ok"] != true {
		t.Fatalf("res = %v (%v)", res, res["error"])
	}
	if len(ex.calls) != 1 || ex.calls[0] != "install-apk:"+apk {
		t.Fatalf("calls = %v", ex.calls)
	}

	// Tampered file must be refused before the executor runs.
	if err := os.WriteFile(apk, append(content, 'x'), 0o600); err != nil {
		t.Fatal(err)
	}
	ex = &fakeExecutor{}
	out = DispatchAction(data, apk, ex)
	res = resultJSON(t, out)
	if res["ok"] != false || len(ex.calls) != 0 {
		t.Fatalf("tampered apk accepted: res=%v calls=%v", res, ex.calls)
	}
}

func TestVerifyAPKFile(t *testing.T) {
	dir := t.TempDir()
	apk := filepath.Join(dir, "a.apk")
	content := []byte("hello apk")
	if err := os.WriteFile(apk, content, 0o600); err != nil {
		t.Fatal(err)
	}
	sha := fmt.Sprintf("%x", sha256Sum(content))
	if err := VerifyAPKFile(apk, sha, int64(len(content))); err != nil {
		t.Fatalf("VerifyAPKFile: %v", err)
	}
	if err := VerifyAPKFile(apk, sha, int64(len(content))+1); err == nil {
		t.Fatal("size mismatch accepted")
	}
	if err := VerifyAPKFile(apk, strings.Repeat("00", 32), int64(len(content))); err == nil {
		t.Fatal("hash mismatch accepted")
	}
	if err := VerifyAPKFile(filepath.Join(dir, "missing.apk"), sha, 9); err == nil {
		t.Fatal("missing file accepted")
	}
}
