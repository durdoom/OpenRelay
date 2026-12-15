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
	"testing"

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

	// The wizard runs first: the controller-token and cookie paths below
	// need the account's secret.
	_, setupResp := setupAdmin(t, ts)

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

	// Admin session cookie authorizes (the setup wizard's session).
	var cookie *http.Cookie
	for _, c := range setupResp.Cookies() {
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
