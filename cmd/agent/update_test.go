package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"testing"

	"openrelay/internal/dist"
	"openrelay/internal/version"
)

// newUpdateFixture spins an httptest server serving a manifest for the
// running platform with the given version and artifact bytes.
func newUpdateFixture(t *testing.T, version string, artifact []byte) *httptest.Server {
	t.Helper()
	name := "openrelay-agent-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	sum := sha256.Sum256(artifact)
	m := dist.Manifest{Version: version, Files: map[string]dist.Entry{
		name: {SHA256: hex.EncodeToString(sum[:]), Size: len(artifact)},
	}}
	mux := http.NewServeMux()
	mux.HandleFunc("/dl/manifest.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(m)
	})
	mux.HandleFunc("/dl/"+name, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(artifact)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func newTestUpdater(t *testing.T, base string, supervised bool, swap *[]string) *updater {
	t.Helper()
	return &updater{
		base:       base,
		partDir:    t.TempDir(),
		supervised: supervised,
		log:        testLogger(t),
		swap: func(newFile string) error {
			if swap != nil {
				*swap = append(*swap, newFile)
			}
			return nil
		},
		client:   &http.Client{},
		dlClient: &http.Client{},
	}
}

func testLogger(t *testing.T) *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

func TestUpdaterSameVersionNoSwap(t *testing.T) {
	artifact := []byte("current binary")
	srv := newUpdateFixture(t, version.String(), artifact)
	var swaps []string
	u := newTestUpdater(t, srv.URL, true, &swaps)
	if err := u.pollOnce(context.Background()); err != nil {
		t.Fatalf("pollOnce: %v", err)
	}
	if len(swaps) != 0 {
		t.Fatal("same version must not swap")
	}
}

func TestUpdaterAppliesNewVersion(t *testing.T) {
	artifact := []byte("new binary bytes")
	srv := newUpdateFixture(t, "newver", artifact)
	var swaps []string
	u := newTestUpdater(t, srv.URL, true, &swaps)
	if err := u.pollOnce(context.Background()); err != nil {
		t.Fatalf("pollOnce: %v", err)
	}
	if len(swaps) != 1 {
		t.Fatalf("expected one swap, got %d", len(swaps))
	}
	b, err := os.ReadFile(swaps[0])
	if err != nil {
		t.Fatalf("read part: %v", err)
	}
	if string(b) != string(artifact) {
		t.Fatal("part file content mismatch")
	}
}

func TestUpdaterRejectsCorruptArtifact(t *testing.T) {
	// Manifest advertises a hash of the true bytes; serve garbage.
	name := "openrelay-agent-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	sum := sha256.Sum256([]byte("true bytes"))
	m := dist.Manifest{Version: "newver", Files: map[string]dist.Entry{
		name: {SHA256: hex.EncodeToString(sum[:]), Size: len("true bytes")},
	}}
	mux := http.NewServeMux()
	mux.HandleFunc("/dl/manifest.json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(m)
	})
	mux.HandleFunc("/dl/"+name, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("garbage bytes"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var swaps []string
	u := newTestUpdater(t, srv.URL, true, &swaps)
	if err := u.pollOnce(context.Background()); err == nil {
		t.Fatal("corrupt artifact must fail")
	}
	if len(swaps) != 0 {
		t.Fatal("corrupt artifact must not swap")
	}
	// Nothing left behind.
	ents, _ := os.ReadDir(u.partDir)
	if len(ents) != 0 {
		t.Fatalf("failed download left %s behind", ents[0].Name())
	}
}

func TestUpdaterUnsupervisedReportsOnly(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("unix is always treated as supervised (service manager restarts)")
	}
	srv := newUpdateFixture(t, "newver", []byte("new binary"))
	var swaps []string
	u := newTestUpdater(t, srv.URL, false, &swaps)
	if err := u.pollOnce(context.Background()); err != nil {
		t.Fatalf("pollOnce: %v", err)
	}
	if len(swaps) != 0 {
		t.Fatal("unsupervised windows must not swap")
	}
}

func TestUpdaterMissingArtifact(t *testing.T) {
	srv := newUpdateFixture(t, "newver", []byte("new binary"))
	// Remove this platform's entry: no artifact for us.
	u := newTestUpdater(t, srv.URL, true, nil)
	// Patch the manifest by wrapping the transport? Simpler: point at a
	// server whose manifest lacks our file.
	name := "openrelay-agent-other-os"
	m := dist.Manifest{Version: "newver", Files: map[string]dist.Entry{
		name: {SHA256: "00", Size: 2},
	}}
	mux := http.NewServeMux()
	mux.HandleFunc("/dl/manifest.json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(m)
	})
	srv2 := httptest.NewServer(mux)
	defer srv2.Close()
	u.base = srv2.URL
	if err := u.pollOnce(context.Background()); err == nil {
		t.Fatal("missing artifact must fail")
	}
	_ = srv.Close
}

func TestHTTPBase(t *testing.T) {
	cases := [][2]string{
		{"ws://host:8080/ws", "http://host:8080"},
		{"wss://host/ws", "https://host"},
		{"ws://host:8080", "http://host:8080"},
	}
	for _, c := range cases {
		if got := httpBase(c[0]); got != c[1] {
			t.Errorf("httpBase(%q) = %q, want %q", c[0], got, c[1])
		}
	}
}
