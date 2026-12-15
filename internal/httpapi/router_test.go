package httpapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"openrelay/internal/metrics"
	"openrelay/internal/ratelimit"
	"openrelay/internal/signaling"
	"openrelay/internal/store"
)

func TestHealthz(t *testing.T) {
	srv := httptest.NewServer(NewRouter(Deps{}))
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["status"] != "ok" {
		t.Fatalf("body %v", body)
	}
}

func TestInstallScript(t *testing.T) {
	// Plain HTTP: ws:// scheme, host baked from the request.
	srv := httptest.NewServer(NewRouter(Deps{}))
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/install.ps1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	s := string(body)
	for _, want := range []string{
		"ws://" + strings.TrimPrefix(srv.URL, "http://") + "/ws",
		"__BASE__/dl/openrelay-agent-windows-", // replaced base, dl URL present
		"OpenRelayAgent",
		"-Uninstall",
		"PROCESSOR_ARCHITECTURE",
	} {
		if want == "__BASE__/dl/openrelay-agent-windows-" {
			// the token itself must be gone, the dl URL must remain
			if strings.Contains(s, "__BASE__") || strings.Contains(s, "__WS__") {
				t.Fatalf("unreplaced template token in script")
			}
			if !strings.Contains(s, srv.URL+"/dl/openrelay-agent-windows-") {
				t.Fatalf("no baked /dl URL")
			}
			continue
		}
		if !strings.Contains(s, want) {
			t.Fatalf("script missing %q", want)
		}
	}

	// TLS request: the script switches to https/wss.
	tlsReq := httptest.NewRequest(http.MethodGet, "https://relay.example.com/install.ps1", nil)
	tlsReq.TLS = &tls.ConnectionState{} // any non-nil TLS state marks https
	rec := httptest.NewRecorder()
	handleInstallScript()(rec, tlsReq)
	tlsBody := rec.Body.String()
	if !strings.Contains(tlsBody, "wss://relay.example.com/ws") || !strings.Contains(tlsBody, "https://relay.example.com/dl/") {
		t.Fatalf("TLS host not baked as wss/https: %s", tlsBody[:200])
	}

	// Behind a TLS-terminating proxy the hop is plain HTTP and the
	// proxy declares the outside scheme in X-Forwarded-Proto; the
	// script must then bake wss/https or the agent dials ws:// into a
	// redirecting vhost and never connects (seen in the field).
	xfpReq := httptest.NewRequest(http.MethodGet, "http://or.timesec.ru/install.ps1", nil)
	xfpReq.Header.Set("X-Forwarded-Proto", "https")
	rec = httptest.NewRecorder()
	handleInstallScript()(rec, xfpReq)
	xfpBody := rec.Body.String()
	if !strings.Contains(xfpBody, "wss://or.timesec.ru/ws") || !strings.Contains(xfpBody, "https://or.timesec.ru/dl/") {
		t.Fatalf("X-Forwarded-Proto not honored: %s", xfpBody[:200])
	}

	// A plain client (no header, no TLS) stays on ws/http — a spoofed
	// header list or a non-https value must not flip the scheme.
	directReq := httptest.NewRequest(http.MethodGet, "http://hub.lan/install.ps1", nil)
	directReq.Header.Set("X-Forwarded-Proto", "ftp, https")
	rec = httptest.NewRecorder()
	handleInstallScript()(rec, directReq)
	if !strings.Contains(rec.Body.String(), "ws://hub.lan/ws") {
		t.Fatalf("non-https XFP value must keep ws:// scheme")
	}
}

func TestWSRateLimited(t *testing.T) {
	// Burst 3: the fourth /ws request from the same address gets 429.
	// A plain GET never reaches the upgrade, but it still consumes a
	// token — exactly what a flood would do.
	srv := httptest.NewServer(NewRouter(Deps{
		WSLimit: ratelimit.New(1, 3, nil),
	}))
	t.Cleanup(srv.Close)

	var last *http.Response
	for i := 0; i < 3; i++ {
		resp, err := http.Get(srv.URL + "/ws")
		if err != nil {
			t.Fatalf("get %d: %v", i, err)
		}
		last = resp
	}
	if last.StatusCode != http.StatusSwitchingProtocols && last.StatusCode != http.StatusBadRequest {
		// A GET without upgrade headers is refused by the upgrader, but
		// AFTER the limiter — any non-429 proves the limiter passed it.
		t.Fatalf("in-burst request got %d, want non-429", last.StatusCode)
	}
	resp, err := http.Get(srv.URL + "/ws")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("over-burst status %d, want 429", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("429 must carry Retry-After")
	}
	// Other endpoints are untouched.
	ok, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ok.Body.Close() }()
	if ok.StatusCode != http.StatusOK {
		t.Fatalf("healthz behind limiter: %d", ok.StatusCode)
	}
}

// stubAuthorize accepts requests carrying the header stubAuthHeader
// (stand-in for the admin plane's Authorize, ADR-015).
type stubAuthorize struct{}

const stubAuthHeader = "Bearer letmein"

func (s *stubAuthorize) Authorize(r *http.Request) bool {
	return r.Header.Get("Authorization") == stubAuthHeader || r.URL.Query().Get("cookie") == "yes"
}

func TestStatsShape(t *testing.T) {
	srv := httptest.NewServer(NewRouter(Deps{Metrics: metrics.New(), Authorize: &stubAuthorize{}}))
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/stats")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous /stats must be 401, got %d", resp.StatusCode)
	}

	authed, err := http.NewRequest("GET", srv.URL+"/stats", nil)
	if err != nil {
		t.Fatal(err)
	}
	authed.Header.Set("Authorization", stubAuthHeader)
	resp2, err := http.DefaultClient.Do(authed)
	if err != nil {
		t.Fatalf("get authed: %v", err)
	}
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp2.StatusCode)
	}
	var snap metrics.Snapshot
	if err := json.NewDecoder(resp2.Body).Decode(&snap); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if snap.Version != "dev" {
		t.Fatalf("version %q", snap.Version)
	}
	if snap.Connections.Hosts != 0 || snap.Connections.Controllers != 0 {
		t.Fatalf("fresh server must report zero connections: %+v", snap.Connections)
	}
}

func TestWebUIRoutes(t *testing.T) {
	srv := httptest.NewServer(NewRouter(Deps{}))
	t.Cleanup(srv.Close)

	for _, p := range []string{"/", "/session/abc", "/index.html"} {
		resp, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatalf("get %s: %v", p, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "OpenRelay") {
			t.Fatalf("route %s: status %d body %.80s", p, resp.StatusCode, body)
		}
	}

	resp, err := http.Post(srv.URL+"/", "text/plain", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST / must be 405, got %d", resp.StatusCode)
	}
}

// stubRegistry serves canned devices; online flags come from the hub.
type stubRegistry struct{ devices []store.Device }

func (s *stubRegistry) ListDevices(_ context.Context) ([]store.Device, error) {
	return s.devices, nil
}

func TestDevicesEndpoint(t *testing.T) {
	hub := signaling.NewHub(nil, nil, nil)
	reg := &stubRegistry{devices: []store.Device{
		{ID: "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1", Name: "desktop", Platform: "windows", Mode: "managed"},
		{ID: "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2", Name: "laptop", Platform: "linux", Mode: "assisted"},
	}}
	srv := httptest.NewServer(NewRouter(Deps{Hub: hub, Metrics: metrics.New(), Registry: reg, Authorize: &stubAuthorize{}}))
	t.Cleanup(srv.Close)

	// Anonymous readers get nothing (ADR-015).
	anon, err := http.Get(srv.URL + "/api/devices")
	if err != nil {
		t.Fatal(err)
	}
	_ = anon.Body.Close()
	if anon.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous status %d, want 401", anon.StatusCode)
	}

	req, err := http.NewRequest("GET", srv.URL+"/api/devices", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", stubAuthHeader)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var got []deviceView
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 devices, got %d", len(got))
	}
	if got[0].Name != "desktop" || got[0].Online {
		t.Fatalf("device[0] = %+v (must be offline)", got[0])
	}
}

func TestDevicesEndpointNoRegistry(t *testing.T) {
	srv := httptest.NewServer(NewRouter(Deps{Authorize: &stubAuthorize{}}))
	t.Cleanup(srv.Close)
	req, err := http.NewRequest("GET", srv.URL+"/api/devices", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", stubAuthHeader)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", resp.StatusCode)
	}
}

// fakeControllerAuth stands in for the admin plane's token service.
type fakeControllerAuth struct {
	codes map[string]bool // code -> valid
	last  string
}

func (f *fakeControllerAuth) VerifyLoginCode(code string) bool { return f.codes[code] }
func (f *fakeControllerAuth) IssueControllerToken() (string, error) {
	return "tok-" + f.last, nil
}

// TestControllerAuth (ADR-012): a good TOTP code mints a token, a bad
// one 401s, the endpoint rate-limits per IP, and without the admin
// plane it responds 503.
func TestControllerAuth(t *testing.T) {
	ca := &fakeControllerAuth{codes: map[string]bool{"123456": true}}
	srv := httptest.NewServer(NewRouter(Deps{ControllerAuth: ca}))
	t.Cleanup(srv.Close)

	post := func(code string) *http.Response {
		t.Helper()
		req, err := http.NewRequest("POST", srv.URL+"/api/controller-auth",
			strings.NewReader(`{"code":"`+code+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("content-type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	resp := post("999999") // wrong code
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong code: %d body %s", resp.StatusCode, body)
	}

	resp = post("123456")
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"token":"tok-"`) {
		t.Fatalf("good code: %d body %s", resp.StatusCode, body)
	}

	// Budget is 5/min burst 5; two spent, so three more good requests
	// pass, the sixth hits 429.
	var last int
	for i := 0; i < 4; i++ {
		r := post("123456")
		last = r.StatusCode
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("over-budget status %d, want 429", last)
	}

	// No admin plane: 503.
	srv2 := httptest.NewServer(NewRouter(Deps{}))
	t.Cleanup(srv2.Close)
	r2, err := http.Post(srv2.URL+"/api/controller-auth", "application/json",
		strings.NewReader(`{"code":"123456"}`))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, r2.Body)
	_ = r2.Body.Close()
	if r2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("no auth plane: %d, want 503", r2.StatusCode)
	}
}
