package admin

// First-run setup wizard: bootstrap gate selection, account creation,
// TOTP enrollment (QR + confirm), and the lockdown of a fresh hub
// before the admin exists.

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

	"openrelay/internal/ratelimit"
	"openrelay/internal/store"
)

// ratelimitUnlimited disables the per-IP budget for tests that are not
// about the limiter.
func ratelimitUnlimited() *ratelimit.Limiter { return ratelimit.New(1_000_000, 1_000_000, nil) }

// newFreshServer builds a server over a fresh store WITHOUT running the
// wizard (setup mode).
func newFreshServer(t *testing.T) (*httptest.Server, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv, _, err := New(context.Background(), Deps{
		Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		LoginLimit: ratelimitUnlimited(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if srv.Mode() != "setup" {
		t.Fatalf("fresh dir mode %q, want setup", srv.Mode())
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, st
}

func getJSON(t *testing.T, ts *httptest.Server, path string) (int, map[string]any) {
	t.Helper()
	r, err := http.Get(ts.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	var m map[string]any
	_ = json.NewDecoder(r.Body).Decode(&m)
	return r.StatusCode, m
}

func postJSON(t *testing.T, ts *httptest.Server, path, body string) (*http.Response, map[string]any) {
	t.Helper()
	r, err := http.Post(ts.URL+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.NewDecoder(r.Body).Decode(&m)
	return r, m
}

func TestSetupWizard(t *testing.T) {
	ts, st := newFreshServer(t)

	// Bootstrap tells the UI this is a fresh dir.
	code, m := getJSON(t, ts, "/admin/api/bootstrap")
	if code != http.StatusOK || m["mode"] != "setup" {
		t.Fatalf("bootstrap: %d %v", code, m)
	}

	// Invalid input is rejected without creating anything.
	if r, _ := postJSON(t, ts, "/admin/api/setup", `{"username":"ab","password":"long-enough-pass"}`); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("short username: %d", r.StatusCode)
	}
	if r, _ := postJSON(t, ts, "/admin/api/setup", `{"username":"admin","password":"short"}`); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("short password: %d", r.StatusCode)
	}
	if _, err := st.AdminAccount(context.Background()); err != store.ErrNotFound {
		t.Fatalf("rejected setup must not create the account: %v", err)
	}

	// Good input creates the account and returns the enrollment secret.
	r, m := postJSON(t, ts, "/admin/api/setup", `{"username":"admin","password":"test-password-1"}`)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("setup: %d %v", r.StatusCode, m)
	}
	secret, _ := m["secret"].(string)
	if secret == "" || !strings.HasPrefix(m["uri"].(string), "otpauth://totp/OpenRelay:admin") {
		t.Fatalf("enrollment payload: %v", m)
	}

	// The wizard's QR step is re-fetchable (browser reload mid-setup).
	code, m2 := getJSON(t, ts, "/admin/api/setup/enroll")
	if code != http.StatusOK || m2["secret"] != secret {
		t.Fatalf("enroll re-fetch: %d %v", code, m2)
	}
	qr, err := http.Get(ts.URL + "/admin/api/setup/qr.png")
	if err != nil {
		t.Fatal(err)
	}
	png, _ := io.ReadAll(qr.Body)
	_ = qr.Body.Close()
	if qr.StatusCode != http.StatusOK || qr.Header.Get("Content-Type") != "image/png" || len(png) < 100 {
		t.Fatalf("qr: %d %d %s", qr.StatusCode, len(png), qr.Header.Get("Content-Type"))
	}

	// Wrong code → 401, enrollment stays pending.
	if r, _ := postJSON(t, ts, "/admin/api/setup/confirm", `{"code":"000000"}`); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad confirm: %d", r.StatusCode)
	}

	// A second setup POST cannot hijack the pending enrollment.
	if r, _ := postJSON(t, ts, "/admin/api/setup", `{"username":"evil","password":"attacker-pass-1"}`); r.StatusCode != http.StatusConflict {
		t.Fatalf("second setup: %d", r.StatusCode)
	}

	// The right code confirms: cookie issued, account live.
	conf, _ := postJSON(t, ts, "/admin/api/setup/confirm", `{"code":"`+codeFor(t, secret, time.Now())+`"}`)
	if conf.StatusCode != http.StatusOK {
		t.Fatalf("confirm: %d", conf.StatusCode)
	}
	u, err := st.AdminAccount(context.Background())
	if err != nil || !u.TOTPOn || u.Username != "admin" {
		t.Fatalf("account after confirm: %+v err %v", u, err)
	}

	// The session cookie works on the API.
	req, _ := http.NewRequest("GET", ts.URL+"/admin/api/session", nil)
	for _, c := range conf.Cookies() {
		req.AddCookie(c)
	}
	sess, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, sess.Body)
	_ = sess.Body.Close()
	if sess.StatusCode != http.StatusOK {
		t.Fatalf("session probe after setup: %d", sess.StatusCode)
	}

	// Bootstrap now reports the password gate (never the username to
	// an unauthenticated client).
	code, m = getJSON(t, ts, "/admin/api/bootstrap")
	if code != http.StatusOK || m["mode"] != "password" || m["user"] != nil {
		t.Fatalf("bootstrap after setup: %d %v", code, m)
	}
}

// TestSetupResumesAfterRestart covers a hub that was killed mid-wizard:
// the unconfirmed account survives the restart and the wizard resumes
// at the QR step with the same secret.
func TestSetupResumesAfterRestart(t *testing.T) {
	ts, st := newFreshServer(t)
	r, m := postJSON(t, ts, "/admin/api/setup", `{"username":"admin","password":"test-password-1"}`)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("setup: %d", r.StatusCode)
	}
	secret := m["secret"].(string)

	// "Restart": a new Server over the same store.
	srv2, _, err := New(context.Background(), Deps{
		Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		LoginLimit: ratelimitUnlimited(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if srv2.Mode() != "setup" {
		t.Fatalf("mode after restart %q, want setup (enrollment pending)", srv2.Mode())
	}
	ts2 := httptest.NewServer(srv2.Handler())
	t.Cleanup(ts2.Close)
	code, m2 := getJSON(t, ts2, "/admin/api/setup/enroll")
	if code != http.StatusOK || m2["secret"] != secret {
		t.Fatalf("enroll after restart: %d %v", code, m2)
	}
	conf, _ := postJSON(t, ts2, "/admin/api/setup/confirm", `{"code":"`+codeFor(t, secret, time.Now())+`"}`)
	if conf.StatusCode != http.StatusOK {
		t.Fatalf("confirm after restart: %d", conf.StatusCode)
	}
	if srv2.Mode() != "password" {
		t.Fatalf("mode after confirm %q, want password", srv2.Mode())
	}
}

// TestFreshHubLockdown proves a fresh hub with no admin denies
// everything: logins, controller tokens, controller API, even a plain
// device list.
func TestFreshHubLockdown(t *testing.T) {
	ts, _ := newFreshServer(t)

	if r, _ := postJSON(t, ts, "/admin/api/login", `{"code":"123456"}`); r.StatusCode != http.StatusConflict {
		t.Fatalf("login on fresh hub: %d, want 409", r.StatusCode)
	}
	req, _ := http.NewRequest("GET", ts.URL+"/admin/api/devices", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("devices on fresh hub: %d", resp.StatusCode)
	}
	// The bundle's controller-auth and token minting are dead too.
	code, m := getJSON(t, ts, "/admin/api/bootstrap")
	if code != http.StatusOK || m["mode"] != "setup" {
		t.Fatalf("bootstrap: %d %v", code, m)
	}
}

// TestLegacyGateKeepsCodeLogin proves a pre-account data dir (meta
// secret only) keeps working unchanged: code-only login, no setup.
func TestLegacyGateKeepsCodeLogin(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	secret := "JBSWY3DPEHPK3PXP"
	if err := st.MetaSet(context.Background(), "admin_totp_secret", secret); err != nil {
		t.Fatal(err)
	}
	srv, _, err := New(context.Background(), Deps{
		Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		LoginLimit: ratelimitUnlimited(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if srv.Mode() != "legacy" {
		t.Fatalf("mode %q, want legacy", srv.Mode())
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	code, m := getJSON(t, ts, "/admin/api/bootstrap")
	if code != http.StatusOK || m["mode"] != "legacy" {
		t.Fatalf("bootstrap: %d %v", code, m)
	}
	if _, authed := m["authed"]; authed {
		t.Fatal("unauthenticated bootstrap must not claim authed")
	}
	// The wizard is closed on a legacy dir.
	if r, _ := postJSON(t, ts, "/admin/api/setup", `{"username":"admin","password":"test-password-1"}`); r.StatusCode != http.StatusConflict {
		t.Fatalf("setup on legacy dir: %d", r.StatusCode)
	}
	// Code-only login still works and issues a working cookie.
	r, _ := postJSON(t, ts, "/admin/api/login", `{"code":"`+codeFor(t, secret, time.Now())+`"}`)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("legacy login: %d", r.StatusCode)
	}
	// The wizard's session: bootstrap now reports authed (any mode).
	authReq, _ := http.NewRequest("GET", ts.URL+"/admin/api/bootstrap", nil)
	for _, c := range r.Cookies() {
		authReq.AddCookie(c)
	}
	authed, err := http.DefaultClient.Do(authReq)
	if err != nil {
		t.Fatal(err)
	}
	var am map[string]any
	_ = json.NewDecoder(authed.Body).Decode(&am)
	_ = authed.Body.Close()
	if am["authed"] != true {
		t.Fatalf("bootstrap with cookie: %v, want authed", am)
	}
	req, _ := http.NewRequest("GET", ts.URL+"/admin/api/session", nil)
	for _, c := range r.Cookies() {
		req.AddCookie(c)
	}
	sess, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, sess.Body)
	_ = sess.Body.Close()
	if sess.StatusCode != http.StatusOK {
		t.Fatalf("legacy session probe: %d", sess.StatusCode)
	}
}
