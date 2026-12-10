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

// fakeHub is a scripted HubView: answers come from maps, kicks counted.
type fakeHub struct {
	online      map[string]bool
	kicked      []string
	controllers int
}

func (f *fakeHub) IsOnline(id string) bool { return f.online[id] }
func (f *fakeHub) KickDevice(id string) bool {
	if !f.online[id] {
		return false
	}
	f.kicked = append(f.kicked, id)
	return true
}
func (f *fakeHub) OnlineControllers() int { return f.controllers }

// newTestServer wires a server with the fake hub and returns the server,
// store, and an authed base request (cookie attached by callers via
// authed()).
func newTestServer(t *testing.T, hub *fakeHub) (*httptest.Server, *store.Store, *http.Request) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv, _, err := New(context.Background(), Deps{Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Hub: hub})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	secret, err := st.MetaGet(context.Background(), "admin_totp_secret")
	if err != nil {
		t.Fatal(err)
	}
	loginBody := `{"code":"` + codeFor(t, secret, time.Now()) + `","remember":false}`
	resp, err := http.Post(ts.URL+"/admin/api/login", "application/json", strings.NewReader(loginBody))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login: %d", resp.StatusCode)
	}
	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "or_admin" {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("login did not set or_admin")
	}
	base, err := http.NewRequest("GET", ts.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	base.AddCookie(cookie)
	return ts, st, base
}

// TestDeviceLifecycle exercises online flag, kick, and delete end to end.
func TestDeviceLifecycle(t *testing.T) {
	hub := &fakeHub{online: map[string]bool{"d1": true}}
	ts, st, base := newTestServer(t, hub)
	ctx := context.Background()
	if err := st.UpsertHost(ctx, "d1", "pc1", "windows", "managed"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetDevicePubKey(ctx, "d1", []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}

	get := func(path string, want int) []byte {
		t.Helper()
		req, err := http.NewRequest("GET", ts.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range base.Cookies() {
			req.AddCookie(c)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s: status %d (want %d) body %s", path, resp.StatusCode, want, b)
		}
		return b
	}
	do := func(method, path string, want int) []byte {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range base.Cookies() {
			req.AddCookie(c)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: status %d (want %d) body %s", method, path, resp.StatusCode, want, b)
		}
		return b
	}

	// Online flag comes from the hub view.
	if !strings.Contains(string(get("/admin/api/devices", 200)), `"online":true`) {
		t.Fatal("d1 should be online")
	}
	// Session probe exposes the controller count.
	if !strings.Contains(string(get("/admin/api/session", 200)), `"controllers":0`) {
		t.Fatal("session probe should carry controllers count")
	}
	// Kick an online device: 200, hub saw it.
	_ = do("POST", "/admin/api/devices/d1/kick", 200)
	if len(hub.kicked) != 1 || hub.kicked[0] != "d1" {
		t.Fatalf("kick not forwarded: %v", hub.kicked)
	}
	// Kick again: now offline → conflict.
	hub.online["d1"] = false
	_ = do("POST", "/admin/api/devices/d1/kick", 409)

	// Delete removes the row and kicks as a side effect.
	hub.online["d1"] = true
	_ = do("DELETE", "/admin/api/devices/d1", 200)
	if _, err := st.GetDevice(ctx, "d1"); err == nil {
		t.Fatal("device row must be gone after delete")
	}
	// Deleting an unknown device is 404.
	_ = do("DELETE", "/admin/api/devices/nope", 404)

	// The audit trail recorded kick and delete.
	audit, err := st.ListAudit(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	sawKick, sawDel := false, false
	for _, e := range audit {
		if e.Action == "device.kick" {
			sawKick = true
		}
		if e.Action == "device.delete" {
			sawDel = true
		}
	}
	if !sawKick || !sawDel {
		t.Fatalf("audit missing kick/delete: %+v", audit)
	}
}

// TestAuditFilter proves the actor/action filters reach the store query.
func TestAuditFilter(t *testing.T) {
	hub := &fakeHub{online: map[string]bool{}}
	ts, st, base := newTestServer(t, hub)
	ctx := context.Background()
	_ = st.Audit(ctx, "admin", "admin.login", "one")
	_ = st.Audit(ctx, "admin", "device.kick", "d9")
	_ = st.Audit(ctx, "server", "admin.secret_created", "")

	get := func(path string, want int) string {
		t.Helper()
		req, err := http.NewRequest("GET", ts.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range base.Cookies() {
			req.AddCookie(c)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s: status %d body %s", path, resp.StatusCode, b)
		}
		return string(b)
	}
	all := get("/admin/api/audit?limit=50", 200)
	if !strings.Contains(all, "device.kick") || !strings.Contains(all, "admin.secret_created") {
		t.Fatalf("unfiltered audit incomplete: %s", all)
	}
	byActor := get("/admin/api/audit?actor=server&limit=50", 200)
	if strings.Contains(byActor, "device.kick") || !strings.Contains(byActor, "admin.secret_created") {
		t.Fatalf("actor filter broken: %s", byActor)
	}
	byPrefix := get("/admin/api/audit?action=device.&limit=50", 200)
	if !strings.Contains(byPrefix, "device.kick") || strings.Contains(byPrefix, "admin.secret_created") {
		t.Fatalf("action-prefix filter broken: %s", byPrefix)
	}
	if !strings.Contains(get("/admin/api/audit?actor=nobody&limit=50", 200), "[]") {
		t.Fatal("unknown actor should yield an empty list")
	}
}
