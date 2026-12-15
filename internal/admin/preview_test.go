package admin

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestDevicePreviewEndpoint covers the thumbnail endpoint gates: unknown
// device 404, disabled toggle 409, offline 409, and the happy path
// serving the hub's JPEG with no-store caching.
func TestDevicePreviewEndpoint(t *testing.T) {
	hub := &fakeHub{
		online:     map[string]bool{"d1": true},
		preview:    map[string][]byte{"d1": {0xff, 0xd8, 0xff, 0xd9, 0x01}},
		previewErr: map[string]error{},
	}
	ts, st, base := newTestServer(t, hub)
	ctx := context.Background()
	if err := st.UpsertHost(ctx, "d1", "pc1", "windows", "managed", ""); err != nil {
		t.Fatal(err)
	}
	// UpsertHost defaults previews to on (column default); an offline
	// second device for the gate tests.
	if err := st.UpsertHost(ctx, "d2", "pc2", "linux", "managed", ""); err != nil {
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

	if got := get("/admin/api/devices/nope/preview.jpg", 404); !strings.Contains(string(got), "not found") {
		t.Fatalf("unknown device body: %s", got)
	}
	if got := get("/admin/api/devices/d2/preview.jpg", 409); !strings.Contains(string(got), "offline") {
		t.Fatalf("offline body: %s", got)
	}

	// Happy path: image bytes with no-store.
	got := get("/admin/api/devices/d1/preview.jpg", 200)
	if string(got) != string(hub.preview["d1"]) {
		t.Fatalf("preview bytes: %v", got)
	}
	req, err := http.NewRequest("GET", ts.URL+"/admin/api/devices/d1/preview.jpg", nil)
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
	if ct := resp.Header.Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("content type %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("cache control %q", cc)
	}

	// Disabled toggle: 409 before the hub is asked.
	if err := st.SetDevicePreviews(ctx, "d1", false); err != nil {
		t.Fatal(err)
	}
	if got := get("/admin/api/devices/d1/preview.jpg", 409); !strings.Contains(string(got), "previews disabled") {
		t.Fatalf("disabled body: %s", got)
	}
}

// TestPatchDevicePreviews covers the PATCH previews field round trip.
func TestPatchDevicePreviews(t *testing.T) {
	hub := &fakeHub{online: map[string]bool{}}
	ts, st, base := newTestServer(t, hub)
	ctx := context.Background()
	if err := st.UpsertHost(ctx, "d1", "pc1", "windows", "managed", ""); err != nil {
		t.Fatal(err)
	}

	patch := func(body string, want int) {
		t.Helper()
		req, err := http.NewRequest("PATCH", ts.URL+"/admin/api/devices/d1", strings.NewReader(body))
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
		if resp.StatusCode != want {
			t.Fatalf("patch %s: status %d (want %d)", body, resp.StatusCode, want)
		}
	}

	patch(`{"previews":false}`, 200)
	dev, err := st.GetDevice(ctx, "d1")
	if err != nil {
		t.Fatal(err)
	}
	if dev.Previews {
		t.Fatal("previews should be off after PATCH false")
	}
	patch(`{"previews":true}`, 200)
	dev, err = st.GetDevice(ctx, "d1")
	if err != nil {
		t.Fatal(err)
	}
	if !dev.Previews {
		t.Fatal("previews should be on after PATCH true")
	}
}
