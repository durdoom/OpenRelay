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
	"sync"
	"testing"
	"time"

	"openrelay/internal/signaling"
	"openrelay/internal/store"
	"openrelay/internal/wol"
)

// fakeHub is a scripted HubView: answers come from maps, kicks counted.
type fakeHub struct {
	mu          sync.Mutex
	online      map[string]bool
	kicked      []string
	controllers int
	session     map[string]signaling.SessionInfo
	// logins is the scripted DeviceLogins answer per device id.
	logins map[string][]signaling.LoginSession
	// preview is the scripted Preview answer: bytes or an error per
	// device id (nil map entry = default success with stubBytes).
	preview    map[string][]byte
	previewErr map[string]error
}

func (f *fakeHub) DeviceLogins(id string) []signaling.LoginSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logins[id]
}
func (f *fakeHub) IsOnline(id string) bool { return f.online[id] }
func (f *fakeHub) KickDevice(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kicked = append(f.kicked, id)
	return f.online[id]
}
func (f *fakeHub) KickSession(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.session[id]; !ok {
		return false
	}
	delete(f.session, id)
	return true
}
func (f *fakeHub) DeviceSession(id string) (signaling.SessionInfo, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	si, ok := f.session[id]
	return si, ok
}
func (f *fakeHub) OnlineControllers() int { return f.controllers }

func (f *fakeHub) Preview(id string, wait time.Duration) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.previewErr[id]; err != nil {
		return nil, err
	}
	if jpeg, ok := f.preview[id]; ok {
		return jpeg, nil
	}
	return []byte{0xff, 0xd8, 0xff, 0xd9}, nil // minimal JPEG sentinel
}

// newTestServer wires a server with the fake hub and returns the server,
// store, and an authed base request (cookie attached by callers via
// authed()).
func newTestServer(t *testing.T, hub *fakeHub) (*httptest.Server, *store.Store, *http.Request) {
	t.Helper()
	return newTestServerWake(t, hub, nil)
}

// newTestServerWake is newTestServer with an injectable Waker (nil =
// the default LAN broadcast).
func newTestServerWake(t *testing.T, hub *fakeHub, wake wol.Waker) (*httptest.Server, *store.Store, *http.Request) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv, _, err := New(context.Background(), Deps{Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Hub: hub, Wake: wake})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	_, authed := setupAdmin(t, ts)
	var cookie *http.Cookie
	for _, c := range authed.Cookies() {
		if c.Name == "or_admin" {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("setup confirm did not set or_admin")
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
	if err := st.UpsertHost(ctx, "d1", "pc1", "windows", "managed", "aabbccddeeff"); err != nil {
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
	hub.online["d1"] = true

	// No active session: the devices row carries no session field, and
	// kick-session conflicts.
	if strings.Contains(string(get("/admin/api/devices", 200)), `"session"`) {
		t.Fatal("idle device must not carry a session field")
	}
	_ = do("POST", "/admin/api/devices/d1/kick-session", 409)

	// An active session shows in the row (controller, transport) and
	// kick-session ends it once, then conflicts.
	hub.mu.Lock()
	hub.session = map[string]signaling.SessionInfo{
		"d1": {Controller: "c1", Transport: "relay", Started: time.Now(), Bytes: 12345},
	}
	hub.mu.Unlock()
	devs := string(get("/admin/api/devices", 200))
	if !strings.Contains(devs, `"session":{"controller":"c1","transport":"relay"`) ||
		!strings.Contains(devs, `"bytes":12345`) {
		t.Fatalf("session badge missing from devices row: %s", devs)
	}
	_ = do("POST", "/admin/api/devices/d1/kick-session", 200)
	_ = do("POST", "/admin/api/devices/d1/kick-session", 409)
	if _, ok := hub.DeviceSession("d1"); ok {
		t.Fatal("kick-session must clear the fake's session")
	}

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
	sawKick, sawDel, sawKickSession := false, false, false
	for _, e := range audit {
		if e.Action == "device.kick" {
			sawKick = true
		}
		if e.Action == "device.delete" {
			sawDel = true
		}
		if e.Action == "device.kick-session" {
			sawKickSession = true
		}
	}
	if !sawKick || !sawDel || !sawKickSession {
		t.Fatalf("audit missing kick/kick-session/delete: %+v", audit)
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

// recordingWaker is a scripted Waker: records MACs, returns a fixed count.
type recordingWaker struct {
	macs []string
	n    int
	err  error
}

func (w *recordingWaker) Wake(_ context.Context, mac string) (int, error) {
	w.macs = append(w.macs, mac)
	return w.n, w.err
}

func TestWakeDevice(t *testing.T) {
	waker := &recordingWaker{n: 3}
	hub := &fakeHub{online: map[string]bool{}}
	ts, st, base := newTestServerWake(t, hub, waker.Wake)
	ctx := context.Background()
	if err := st.UpsertHost(ctx, "d1", "pc1", "windows", "managed", "aabbccddeeff"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertHost(ctx, "d2", "pc2", "linux", "managed", ""); err != nil {
		t.Fatal(err)
	}

	post := func(id string, want int) string {
		t.Helper()
		req, err := http.NewRequest("POST", ts.URL+"/admin/api/devices/"+id+"/wake", nil)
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
			t.Fatalf("wake %s: status %d body %s", id, resp.StatusCode, b)
		}
		return string(b)
	}

	// Known device with a MAC: the waker fires, the response carries the
	// MAC and frame count, and the audit trail records the action.
	body := post("d1", 200)
	if !strings.Contains(body, `"mac":"aabbccddeeff"`) || !strings.Contains(body, `"packets":3`) {
		t.Fatalf("wake response wrong: %s", body)
	}
	if len(waker.macs) != 1 || waker.macs[0] != "aabbccddeeff" {
		t.Fatalf("waker got %v", waker.macs)
	}
	audit, err := st.ListAuditFiltered(ctx, 10, "", "device.wake")
	if err != nil || len(audit) != 1 || !strings.Contains(audit[0].Details, "aabbccddeeff") {
		t.Fatalf("audit row missing: %v %+v", err, audit)
	}

	// No MAC recorded yet: 409 with a helpful message.
	post("d2", 409)

	// Unknown device: 404.
	post("zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz", 404)

	// The devices listing exposes wol_mac so the UI can gate the button.
	req, _ := http.NewRequest("GET", ts.URL+"/admin/api/devices", nil)
	for _, c := range base.Cookies() {
		req.AddCookie(c)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var rows []struct {
		ID     string `json:"id"`
		WoLMAC string `json:"wol_mac"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		t.Fatal(err)
	}
	macs := map[string]string{}
	for _, r := range rows {
		macs[r.ID] = r.WoLMAC
	}
	if macs["d1"] != "aabbccddeeff" || macs["d2"] != "" {
		t.Fatalf("devices listing macs wrong: %v", macs)
	}
}

func TestWakeDeviceWakerFailure(t *testing.T) {
	waker := &recordingWaker{err: context.DeadlineExceeded}
	hub := &fakeHub{online: map[string]bool{}}
	ts, st, base := newTestServerWake(t, hub, waker.Wake)
	ctx := context.Background()
	if err := st.UpsertHost(ctx, "d1", "pc1", "windows", "managed", "aabbccddeeff"); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", ts.URL+"/admin/api/devices/d1/wake", nil)
	for _, c := range base.Cookies() {
		req.AddCookie(c)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("waker failure: status %d, want 500", resp.StatusCode)
	}
	// No audit row on failure — the action did not happen.
	audit, _ := st.ListAuditFiltered(ctx, 10, "", "device.wake")
	if len(audit) != 0 {
		t.Fatalf("failed wake must not be audit-logged: %+v", audit)
	}
}

// TestDeviceLoginsExposed checks the devices API carries the hub's
// login-session snapshot (session targeting): the admin UI's picker
// reads it from here.
func TestDeviceLoginsExposed(t *testing.T) {
	hub := &fakeHub{
		online: map[string]bool{"d1": true},
		logins: map[string][]signaling.LoginSession{
			"d1": {
				{ID: "console", User: "CORP\\alice", State: "active", Name: "Console"},
				{ID: "3", User: "CORP\\bob", State: "disconnected", Name: "RDP-Tcp#2"},
			},
		},
	}
	ts, st, base := newTestServer(t, hub)
	ctx := context.Background()
	if err := st.UpsertHost(ctx, "d1", "ts-host", "windows", "managed", "aabbccddeeff"); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest("GET", ts.URL+"/admin/api/devices", nil)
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
	if resp.StatusCode != 200 {
		t.Fatalf("devices: status %d body %s", resp.StatusCode, b)
	}
	for _, want := range []string{
		`"logins"`,
		`"id":"console"`,
		`"user":"CORP\\alice"`,
		`"id":"3"`,
		`"name":"RDP-Tcp#2"`,
	} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("devices response missing %s: %s", want, b)
		}
	}
}

func TestSessionsEndpoint(t *testing.T) {
	hub := &fakeHub{online: map[string]bool{}}
	ts, st, base := newTestServer(t, hub)
	ctx := context.Background()
	recs := []store.SessionRecord{
		{DeviceID: "d1", Controller: "c1", Transport: "relay",
			StartedAt: 1000, EndedAt: 1065, DurationMS: 65000,
			BytesTX: 1 << 20, InputEvents: 7},
		{DeviceID: "d2", Controller: "c2",
			StartedAt: 2000, EndedAt: 2004, DurationMS: 4000, BytesTX: -1},
	}
	for _, r := range recs {
		if err := st.InsertSession(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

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

	all := get("/admin/api/sessions", 200)
	if !strings.Contains(all, `"device":"d1"`) || !strings.Contains(all, `"controller":"c1"`) ||
		!strings.Contains(all, `"bytes_tx":1048576`) || !strings.Contains(all, `"input_events":7`) {
		t.Fatalf("sessions listing incomplete: %s", all)
	}
	filtered := get("/admin/api/sessions?device=d2", 200)
	if strings.Contains(filtered, `"device":"d1"`) || !strings.Contains(filtered, `"device":"d2"`) {
		t.Fatalf("device filter broken: %s", filtered)
	}
	if !strings.Contains(filtered, `"bytes_tx":-1`) {
		t.Fatalf("p2p bytes marker lost: %s", filtered)
	}

	// Without the admin cookie: 401.
	resp, err := http.Get(ts.URL + "/admin/api/sessions")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthed sessions: %d", resp.StatusCode)
	}
}
