// TestServerAuthorize (ADR-015): the controller API gate accepts a
// valid admin session cookie or a valid controller token, and rejects
// anonymous readers — nothing is visible without auth.
package admin

import (
	"context"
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

func TestServerAuthorize(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv, _, err := New(context.Background(), Deps{Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	secret, err := st.MetaGet(context.Background(), "admin_totp_secret")
	if err != nil {
		t.Fatal(err)
	}

	// Anonymous: neither cookie nor token — nothing passes.
	req, _ := http.NewRequest("GET", ts.URL+"/admin/api/devices", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous admin status %d", resp.StatusCode)
	}
	if srv.Authorize(req) {
		t.Fatal("anonymous request must not authorize")
	}

	// Controller token authorizes; a forged one does not.
	tok, err := srv.IssueControllerToken()
	if err != nil {
		t.Fatal(err)
	}
	bearer := func(v string) *http.Request {
		r, _ := http.NewRequest("GET", "http://x/api/devices", nil)
		r.Header.Set("Authorization", "Bearer "+v)
		return r
	}
	if !srv.Authorize(bearer(tok)) {
		t.Fatal("valid controller token must authorize")
	}
	if srv.Authorize(bearer(tok + "x")) {
		t.Fatal("forged controller token must not authorize")
	}

	// Admin session cookie authorizes.
	code := codeFor(t, secret, time.Now())
	loginResp, err := http.Post(ts.URL+"/admin/api/login", "application/json",
		strings.NewReader(`{"code":"`+code+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loginResp.Body.Close() }()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login status %d", loginResp.StatusCode)
	}
	var cookie *http.Cookie
	for _, c := range loginResp.Cookies() {
		if c.Name == "or_admin" {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("no or_admin cookie set")
	}
	withCookie, _ := http.NewRequest("GET", "http://x/api/devices", nil)
	withCookie.AddCookie(cookie)
	if !srv.Authorize(withCookie) {
		t.Fatal("valid admin cookie must authorize")
	}
}
