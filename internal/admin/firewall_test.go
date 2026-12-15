package admin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"openrelay/internal/store"
)

// postFirewall posts to the endpoint with the authed cookie and returns
// the decoded JSON body.
func postFirewall(t *testing.T, ts *httptest.Server, cookie *http.Cookie, want int) map[string]any {
	t.Helper()
	req, err := http.NewRequest("POST", ts.URL+"/admin/api/firewall", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		t.Fatalf("status %d (want %d) body %s", resp.StatusCode, want, b)
	}
	var body map[string]any
	if err := json.Unmarshal(b, &body); err != nil {
		t.Fatalf("body %s: %v", b, err)
	}
	return body
}

// adminCookie extracts the or_admin cookie from a setup response (or an
// authed base request's cookies).
func adminCookie(t *testing.T, src interface{ Cookies() []*http.Cookie }) *http.Cookie {
	t.Helper()
	for _, c := range src.Cookies() {
		if c.Name == "or_admin" {
			return c
		}
	}
	t.Fatal("no or_admin cookie")
	return nil
}

// TestFirewallEndpoint covers the disabled path: no installer wired.
func TestFirewallEndpoint(t *testing.T) {
	hub := &fakeHub{online: map[string]bool{}}
	ts, _, base := newTestServer(t, hub)
	var cookieReq interface{ Cookies() []*http.Cookie } = base
	body := postFirewall(t, ts, adminCookie(t, cookieReq), 503)
	if !strings.Contains(body["error"].(string), "unavailable") {
		t.Fatalf("disabled body: %v", body)
	}
}

// TestFirewallEndpointRuns covers the wired installer: success (200 +
// netsh output + port echo) and failure (500 with the first output line
// folded into the error).
func TestFirewallEndpointRuns(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	calls := 0
	var gotPort int
	srv, _, err := New(context.Background(), Deps{
		Store: st, Log: log,
		Firewall: func(port int) (string, error) {
			calls++
			gotPort = port
			return "Ok.\nAdded rule.", nil
		},
		HubPort: 8080,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	_, authed := setupAdmin(t, ts)
	body := postFirewall(t, ts, adminCookie(t, authed), 200)
	if calls != 1 || gotPort != 8080 {
		t.Fatalf("installer called %d times with port %d", calls, gotPort)
	}
	if body["status"] != "ok" || body["port"].(float64) != 8080 {
		t.Fatalf("success body: %v", body)
	}

	srv2, _, err := New(context.Background(), Deps{
		Store: st, Log: log,
		Firewall: func(int) (string, error) {
			return "The requested operation requires elevation.", errors.New("exit status 1")
		},
		HubPort: 8080,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts2 := httptest.NewServer(srv2.Handler())
	t.Cleanup(ts2.Close)
	// Same store, same admin secret: the first server's cookie carries
	// over; a second setup would 409 ("admin already exists").
	body = postFirewall(t, ts2, adminCookie(t, authed), 500)
	if !strings.Contains(body["error"].(string), "requires elevation") {
		t.Fatalf("failure body lacks netsh line: %v", body)
	}
}
