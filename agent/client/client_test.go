package client

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"openrelay/agent/identity"
	"openrelay/internal/signaling"
)

// pipeConn is an in-memory signaling.Conn for tests; writes land in the
// peer's inbox.
type pipeConn struct {
	in     chan *signaling.Envelope
	out    chan *signaling.Envelope
	closed chan struct{}
	once   sync.Once
}

func newPipe() (a, b *pipeConn) {
	a = &pipeConn{in: make(chan *signaling.Envelope, 32), closed: make(chan struct{})}
	b = &pipeConn{in: make(chan *signaling.Envelope, 32), closed: make(chan struct{})}
	a.out, b.out = b.in, a.in
	return a, b
}

func (p *pipeConn) ReadEnvelope() (*signaling.Envelope, error) {
	select {
	case env, ok := <-p.in:
		if !ok {
			return nil, errors.New("closed")
		}
		return env, nil
	case <-p.closed:
		return nil, errors.New("closed")
	}
}

func (p *pipeConn) WriteEnvelope(e *signaling.Envelope) error {
	select {
	case p.out <- e:
		return nil
	case <-p.closed:
		return errors.New("closed")
	}
}

func (p *pipeConn) Close() error {
	p.once.Do(func() { close(p.closed) })
	return nil
}

type stubDialer struct{ conn signaling.Conn }

func (d stubDialer) Dial(context.Context, string) (signaling.Conn, error) { return d.conn, nil }

type dialerFunc func(ctx context.Context, url string) (signaling.Conn, error)

func (f dialerFunc) Dial(ctx context.Context, url string) (signaling.Conn, error) {
	return f(ctx, url)
}

func mustRecv(t *testing.T, ch <-chan *signaling.Envelope) *signaling.Envelope {
	t.Helper()
	select {
	case env := <-ch:
		return env
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for envelope")
		return nil
	}
}

func TestSessionHandshake(t *testing.T) {
	id, err := identity.Generate("test-host")
	if err != nil {
		t.Fatal(err)
	}
	agent, server := newPipe()
	c := New(Options{ServerURL: "ws://unused/ws", Identity: id, Dialer: stubDialer{conn: agent}})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- c.session(ctx) }()

	hello := mustRecv(t, server.in)
	if hello.Type != signaling.TypeHello || hello.V != signaling.ProtoVersion {
		t.Fatalf("bad hello envelope: %+v", hello)
	}
	var hp signaling.HelloPayload
	if err := signaling.DecodePayload(hello, &hp); err != nil {
		t.Fatal(err)
	}
	if hp.Role != signaling.RoleHost || hp.DeviceID != id.DeviceID || hp.Name != "test-host" {
		t.Fatalf("bad hello payload: %+v", hp)
	}

	if err := server.WriteEnvelope(&signaling.Envelope{
		V:       signaling.ProtoVersion,
		Type:    signaling.TypeWelcome,
		Payload: signaling.MustPayload(signaling.WelcomePayload{DeviceID: id.DeviceID, Proto: 1, Server: "openrelay/test", ICE: []signaling.ICEServer{}}),
	}); err != nil {
		t.Fatal(err)
	}
	if err := server.WriteEnvelope(&signaling.Envelope{
		V:       signaling.ProtoVersion,
		Type:    signaling.TypeCtrl,
		From:    "ffffffffffffffffffffffffffffffff",
		Payload: signaling.MustPayload(map[string]bool{"input": true}),
	}); err != nil {
		t.Fatal(err)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("session should end cleanly on cancel, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("session did not return after cancel")
	}
}

func TestRunReconnectsAfterFailure(t *testing.T) {
	id, err := identity.Generate("retry-host")
	if err != nil {
		t.Fatal(err)
	}
	agent, server := newPipe()

	attempts := 0
	var mu sync.Mutex
	d := dialerFunc(func(context.Context, string) (signaling.Conn, error) {
		mu.Lock()
		defer mu.Unlock()
		attempts++
		if attempts == 1 {
			return nil, errors.New("boom")
		}
		return agent, nil
	})
	c := New(Options{
		ServerURL:      "ws://unused/ws",
		Identity:       id,
		Dialer:         d,
		InitialBackoff: time.Millisecond,
		MaxBackoff:     2 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- c.Run(ctx) }()

	mustRecv(t, server.in) // hello from the successful attempt

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("run did not return after cancel")
	}

	mu.Lock()
	defer mu.Unlock()
	if attempts < 2 {
		t.Fatalf("expected at least 2 dial attempts, got %d", attempts)
	}
}

func TestJitterStaysInBounds(t *testing.T) {
	base := 100 * time.Millisecond
	for i := 0; i < 200; i++ {
		got := jitter(base)
		if got < 80*time.Millisecond || got > 120*time.Millisecond {
			t.Fatalf("jitter out of ±20%% bounds: %v", got)
		}
	}
}
