package httpapi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
)

func distFS() fstest.MapFS {
	return fstest.MapFS{
		"openrelay-agent-windows-amd64.exe": &fstest.MapFile{Data: []byte("MZfake-agent-binary")},
		"openrelay-agent-darwin-arm64":      &fstest.MapFile{Data: []byte("fake-mach-o")},
		".gitkeep":                          &fstest.MapFile{Data: []byte("")},
	}
}

func TestDistroServe(t *testing.T) {
	srv := httptest.NewServer(NewRouter(Deps{Dist: distFS()}))
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/dl/openrelay-agent-windows-amd64.exe")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/octet-stream" {
		t.Fatalf("content type %q", got)
	}
	if got := resp.Header.Get("Content-Disposition"); got != `attachment; filename="openrelay-agent-windows-amd64.exe"` {
		t.Fatalf("disposition %q", got)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "MZfake-agent-binary" {
		t.Fatalf("body %q", body)
	}
}

func TestDistroMissingAndGarbage(t *testing.T) {
	srv := httptest.NewServer(NewRouter(Deps{Dist: distFS()}))
	t.Cleanup(srv.Close)

	for _, path := range []string{
		"/dl/openrelay-agent-linux-amd64",         // valid shape, not embedded
		"/dl/openrelay-agent-windows-amd64",       // windows needs .exe
		"/dl/README.md",                           // wrong shape
		"/dl/.gitkeep",                            // placeholder is not servable
		"/dl/openrelay-agent-linux-amd64.exe.bak", // regex rejects odd suffixes
	} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("get %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s: status %d, want 404", path, resp.StatusCode)
		}
	}
}

func TestDistroIndexAndNilFS(t *testing.T) {
	srv := httptest.NewServer(NewRouter(Deps{Dist: distFS()}))
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/dl")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	// Sorted artifact list; the .gitkeep placeholder must not appear.
	want := `{"agents":["openrelay-agent-darwin-arm64","openrelay-agent-windows-amd64.exe"]}`
	if string(body) != want+"\n" {
		t.Fatalf("index body %q, want %q", body, want)
	}

	empty := httptest.NewServer(NewRouter(Deps{}))
	t.Cleanup(empty.Close)
	resp2, err := http.Get(empty.URL + "/dl/openrelay-agent-linux-amd64")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("nil dist: status %d, want 404", resp2.StatusCode)
	}
}
