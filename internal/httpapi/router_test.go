package httpapi

import (
	"context"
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

func TestStatsShape(t *testing.T) {
	srv := httptest.NewServer(NewRouter(Deps{Metrics: metrics.New()}))
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/stats")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var snap metrics.Snapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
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
	srv := httptest.NewServer(NewRouter(Deps{Hub: hub, Metrics: metrics.New(), Registry: reg}))
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/api/devices")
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
	srv := httptest.NewServer(NewRouter(Deps{}))
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + "/api/devices")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", resp.StatusCode)
	}
}
