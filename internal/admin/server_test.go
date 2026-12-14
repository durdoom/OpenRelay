package admin

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"openrelay/internal/store"
)

func testServer(t *testing.T) (*httptest.Server, *store.Store, string) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv, created, err := New(context.Background(), Deps{Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Fatal("fresh store should create the TOTP secret")
	}
	// The fresh secret was logged; pull it from the store to compute codes.
	secret, err := st.MetaGet(context.Background(), "admin_totp_secret")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, st, secret
}

func codeFor(t *testing.T, secret string, at time.Time) string {
	t.Helper()
	c, err := totp(secret, uint64(at.Unix())/30)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// login posts a code and returns the client (with cookie on success).
func login(t *testing.T, ts *httptest.Server, code string) *http.Response {
	t.Helper()
	resp, err := http.Post(ts.URL+"/admin/api/login", "application/json",
		strings.NewReader(`{"code":"`+code+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func getWithCookie(t *testing.T, ts *httptest.Server, path string, resp *http.Response) (*http.Response, []byte) {
	t.Helper()
	cookies := resp.Cookies()
	req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Body.Close() })
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return r, body
}

func TestLoginFlow(t *testing.T) {
	ts, _, secret := testServer(t)
	now := time.Now()

	// Bad code → 401.
	if r := login(t, ts, "000000"); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad code: %d", r.StatusCode)
	}
	// Good code → 200 + cookie.
	good := codeFor(t, secret, now)
	resp := login(t, ts, good)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("good code: %d", resp.StatusCode)
	}
	if len(resp.Cookies()) != 1 || resp.Cookies()[0].Value == "" {
		t.Fatal("login must set the session cookie")
	}

	// Session probe with the cookie works; without it — 401.
	r, body := getWithCookie(t, ts, "/admin/api/session", resp)
	if r.StatusCode != http.StatusOK || !strings.Contains(string(body), "true") {
		t.Fatalf("session probe: %d %s", r.StatusCode, body)
	}
	r2, err := http.Get(ts.URL + "/admin/api/session")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r2.Body.Close() }()
	if r2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated probe: %d", r2.StatusCode)
	}

	// Devices (empty registry) and audit both answer with the cookie.
	r3, body3 := getWithCookie(t, ts, "/admin/api/devices", resp)
	if r3.StatusCode != http.StatusOK || string(body3) != "[]\n" {
		t.Fatalf("devices: %d %q", r3.StatusCode, body3)
	}
	r4, body4 := getWithCookie(t, ts, "/admin/api/audit?limit=10", resp)
	if r4.StatusCode != http.StatusOK {
		t.Fatalf("audit: %d", r4.StatusCode)
	}
	var entries []store.AuditEntry
	if err := json.Unmarshal(body4, &entries); err != nil || len(entries) == 0 {
		t.Fatalf("audit entries: %d, err %v", len(entries), err)
	}
	// login + login_failed are both on the trail.
	actions := map[string]bool{}
	for _, e := range entries {
		actions[e.Action] = true
	}
	if !actions["admin.login"] || !actions["admin.login_failed"] {
		t.Fatalf("audit missing login entries: %v", actions)
	}

	// Logout clears the session.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/admin/api/logout", nil)
	for _, c := range resp.Cookies() {
		req.AddCookie(c)
	}
	r5, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r5.Body.Close() }()
	if r5.StatusCode != http.StatusOK {
		t.Fatalf("logout: %d", r5.StatusCode)
	}
}

func TestDeviceManagement(t *testing.T) {
	ts, st, secret := testServer(t)
	ctx := context.Background()
	if err := st.UpsertHost(ctx, "aa", "old-name", "windows", "assisted", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.SetDevicePubKey(ctx, "aa", []byte(strings.Repeat("p", 32))); err != nil {
		t.Fatal(err)
	}

	resp := login(t, ts, codeFor(t, secret, time.Now()))

	// Devices list carries the fingerprint.
	r, body := getWithCookie(t, ts, "/admin/api/devices", resp)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("devices: %d", r.StatusCode)
	}
	var rows []deviceRow
	if err := json.Unmarshal(body, &rows); err != nil || len(rows) != 1 {
		t.Fatalf("rows: %d err %v", len(rows), err)
	}
	if rows[0].KeyFP == "" || rows[0].Name != "old-name" {
		t.Fatalf("row: %+v", rows[0])
	}

	// Rename + mode change.
	patch := func(body string) int {
		req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/admin/api/devices/aa",
			strings.NewReader(body))
		for _, c := range resp.Cookies() {
			req.AddCookie(c)
		}
		pr, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pr.Body.Close() }()
		return pr.StatusCode
	}
	if code := patch(`{"name":"new-name","mode":"managed"}`); code != http.StatusOK {
		t.Fatalf("patch: %d", code)
	}
	if code := patch(`{"mode":"sneaky"}`); code != http.StatusBadRequest {
		t.Fatalf("bad mode: %d", code)
	}
	if code := patch(`{}`); code != http.StatusBadRequest {
		t.Fatalf("empty patch: %d", code)
	}

	d, err := st.GetDevice(ctx, "aa")
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != "new-name" || d.Mode != "managed" {
		t.Fatalf("device after patch: %+v", d)
	}

	// Reset key → pubkey nil again (next connect = TOFU).
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/admin/api/devices/aa/reset-key", nil)
	for _, c := range resp.Cookies() {
		req.AddCookie(c)
	}
	rr, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rr.Body.Close() }()
	if rr.StatusCode != http.StatusOK {
		t.Fatalf("reset-key: %d", rr.StatusCode)
	}
	pk, err := st.DevicePubKey(ctx, "aa")
	if err != nil || pk != nil {
		t.Fatalf("pubkey after reset: (%v, %v)", pk, err)
	}

	// Audit shows the mutations, newest first.
	list, err := st.ListAudit(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if list[0].Action != "device.key_reset" {
		t.Fatalf("newest audit action %q", list[0].Action)
	}
}

func TestLoginRateLimit(t *testing.T) {
	ts, _, _ := testServer(t)
	// Limit is 5/min burst 5 per IP: the 6th attempt is 429.
	for i := 0; i < 5; i++ {
		if r := login(t, ts, "000000"); r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i+1, r.StatusCode)
		}
	}
	if r := login(t, ts, "000000"); r.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("6th attempt: %d, want 429", r.StatusCode)
	}
}

func TestUIPageServed(t *testing.T) {
	ts, _, _ := testServer(t)
	r, err := http.Get(ts.URL + "/admin/")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("ui: %d", r.StatusCode)
	}
	body, _ := io.ReadAll(r.Body)
	if !strings.Contains(string(body), "OpenRelay admin") {
		t.Fatal("ui page must be served")
	}
	// API paths under /admin/api/ without a session stay 401 (no HTML leak).
	r2, err := http.Get(ts.URL + "/admin/api/devices")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r2.Body.Close() }()
	if r2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("api under ui prefix: %d", r2.StatusCode)
	}
}
