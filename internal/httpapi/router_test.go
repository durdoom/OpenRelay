package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"openrelay/internal/metrics"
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
