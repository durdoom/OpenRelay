package client

import (
	"context"
	"encoding/base64"
	"testing"

	"openrelay/agent/identity"
	"openrelay/internal/signaling"
)

// startPreviewSession runs one handshake so the client sits in its post-
// welcome read loop; the returned conn is the hub side.
func startPreviewSession(t *testing.T, opts Options) (server *pipeConn, cancel func()) {
	t.Helper()
	id, err := identity.Generate("test-host")
	if err != nil {
		t.Fatal(err)
	}
	opts.ServerURL = "ws://unused/ws"
	opts.Identity = id
	agent, srv := newPipe()
	opts.Dialer = stubDialer{conn: agent}
	c := New(opts)
	ctx, cf := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- c.session(ctx) }()
	if mustRecv(t, srv.in).Env.Type != signaling.TypeHello {
		t.Fatal("expected hello first")
	}
	if err := srv.WriteEnvelope(&signaling.Envelope{
		V:       signaling.ProtoVersion,
		Type:    signaling.TypeWelcome,
		Payload: signaling.MustPayload(signaling.WelcomePayload{DeviceID: id.DeviceID, Proto: 1, Server: "openrelay/test", ICE: []signaling.ICEServer{}}),
	}); err != nil {
		t.Fatal(err)
	}
	return srv, func() {
		cf()
		go func() {
			if err := <-errCh; err != nil {
				t.Logf("session ended: %v", err)
			}
		}()
	}
}

// TestClientPreviewDisabled answers a thumbnail request with the
// disabled error when no Preview function is wired (privacy default is
// on, but nil disables outright).
func TestClientPreviewDisabled(t *testing.T) {
	server, stop := startPreviewSession(t, Options{})
	defer stop()
	_ = server.WriteEnvelope(&signaling.Envelope{V: signaling.ProtoVersion, Type: signaling.TypePreview, ID: "req-1"})
	env := mustRecv(t, server.in).Env
	if env.Type != signaling.TypePreview || env.To != "req-1" {
		t.Fatalf("bad reply envelope: %+v", env)
	}
	var pp signaling.PreviewPayload
	if err := signaling.DecodePayload(env, &pp); err != nil {
		t.Fatal(err)
	}
	if pp.Error == "" || pp.Data != "" {
		t.Fatalf("disabled reply must carry an error: %+v", pp)
	}
}

// TestClientPreviewServesJPEG covers the happy path: the wired Preview
// function's JPEG comes back base64-encoded, correlated by request id.
func TestClientPreviewServesJPEG(t *testing.T) {
	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0, 7}
	server, stop := startPreviewSession(t, Options{Preview: func() ([]byte, error) { return jpeg, nil }})
	defer stop()
	_ = server.WriteEnvelope(&signaling.Envelope{V: signaling.ProtoVersion, Type: signaling.TypePreview, ID: "req-2"})
	env := mustRecv(t, server.in).Env
	if env.To != "req-2" {
		t.Fatalf("reply not correlated: %+v", env)
	}
	var pp signaling.PreviewPayload
	if err := signaling.DecodePayload(env, &pp); err != nil {
		t.Fatal(err)
	}
	if pp.Error != "" {
		t.Fatalf("unexpected error: %q", pp.Error)
	}
	got, err := base64.StdEncoding.DecodeString(pp.Data)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(jpeg) {
		t.Fatalf("jpeg bytes: %v", got)
	}
}

// TestClientPreviewRateLimited holds the min interval: an immediate
// second request answers with the rate-limit error instead of another
// capture.
func TestClientPreviewRateLimited(t *testing.T) {
	calls := 0
	server, stop := startPreviewSession(t, Options{Preview: func() ([]byte, error) { calls++; return []byte{1}, nil }})
	defer stop()
	_ = server.WriteEnvelope(&signaling.Envelope{V: signaling.ProtoVersion, Type: signaling.TypePreview, ID: "req-1"})
	env := mustRecv(t, server.in).Env
	var pp signaling.PreviewPayload
	if err := signaling.DecodePayload(env, &pp); err != nil || pp.Data == "" {
		t.Fatalf("first preview: %+v err %v", pp, err)
	}
	_ = server.WriteEnvelope(&signaling.Envelope{V: signaling.ProtoVersion, Type: signaling.TypePreview, ID: "req-2"})
	env = mustRecv(t, server.in).Env
	if err := signaling.DecodePayload(env, &pp); err != nil {
		t.Fatal(err)
	}
	if pp.Error != "preview rate limited" {
		t.Fatalf("second preview must be rate limited: %+v", pp)
	}
	if calls != 1 {
		t.Fatalf("capture called %d times", calls)
	}
}
