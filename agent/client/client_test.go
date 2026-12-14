package client

import (
	"context"
	"errors"
	"image"
	"image/color"
	"sync"
	"testing"
	"time"

	"openrelay/agent/identity"
	"openrelay/agent/passcred"
	"openrelay/agent/session"
	"openrelay/internal/signaling"
)

// pipeConn is an in-memory signaling.Conn for tests; writes land in the
// peer's inbox. Binary frames carry through the same channel.
type pipeConn struct {
	in     chan *signaling.Message
	out    chan *signaling.Message
	closed chan struct{}
	once   sync.Once
}

func newPipe() (a, b *pipeConn) {
	a = &pipeConn{in: make(chan *signaling.Message, 32), closed: make(chan struct{})}
	b = &pipeConn{in: make(chan *signaling.Message, 32), closed: make(chan struct{})}
	a.out, b.out = b.in, a.in
	return a, b
}

func (p *pipeConn) Read() (*signaling.Message, error) {
	select {
	case m, ok := <-p.in:
		if !ok {
			return nil, errors.New("closed")
		}
		return m, nil
	case <-p.closed:
		return nil, errors.New("closed")
	}
}

func (p *pipeConn) WriteEnvelope(e *signaling.Envelope) error {
	select {
	case p.out <- &signaling.Message{Env: e}:
		return nil
	case <-p.closed:
		return errors.New("closed")
	}
}

func (p *pipeConn) WriteBinary(b []byte) error {
	select {
	case p.out <- &signaling.Message{Binary: true, Data: b}:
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

func mustRecv(t *testing.T, ch <-chan *signaling.Message) *signaling.Message {
	t.Helper()
	select {
	case m := <-ch:
		return m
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

	hello := mustRecv(t, server.in).Env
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

	_ = mustRecv(t, server.in).Env // hello from the successful attempt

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

// imgSource emits tiny RGBA frames for the session manager.
type imgSource struct{ n int }

func (s *imgSource) Frame() (image.Image, error) {
	s.n++
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	img.Set(10, 10, color.RGBA{R: uint8(s.n), G: 200, B: 100, A: 255})
	return img, nil
}

// TestClientNegotiatesBinaryRelay runs the full client loop over an
// in-memory pipe: hello announces proto 2, the welcome echoes it, and a
// relay-transport offer then streams media as raw binary frames. This
// pins the negotiation order — the sender flag must be refreshed AFTER
// the welcome (it used to be captured before, silently disabling binary
// frames for the whole session).
func TestClientNegotiatesBinaryRelay(t *testing.T) {
	id, err := identity.Generate("test-host")
	if err != nil {
		t.Fatal(err)
	}
	hash, err := passcred.Hash("pw")
	if err != nil {
		t.Fatal(err)
	}
	mgr := session.NewManager(session.Config{
		PasswordHash: hash,
		Source:       &imgSource{},
		Mode:         signaling.ModeManaged,
	})
	agent, server := newPipe()
	c := New(Options{ServerURL: "ws://unused/ws", Identity: id, Dialer: stubDialer{conn: agent}, Manager: mgr})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- c.session(ctx) }()

	hello := mustRecv(t, server.in).Env
	var hp signaling.HelloPayload
	if err := signaling.DecodePayload(hello, &hp); err != nil || hp.Proto != signaling.ProtoVersion {
		t.Fatalf("hello must announce proto %d: %+v (err %v)", signaling.ProtoVersion, hp, err)
	}
	if err := server.WriteEnvelope(&signaling.Envelope{
		V:    signaling.ProtoVersion,
		Type: signaling.TypeWelcome,
		Payload: signaling.MustPayload(signaling.WelcomePayload{
			DeviceID: id.DeviceID, Proto: 2, Server: "openrelay/test", ICE: []signaling.ICEServer{},
		}),
	}); err != nil {
		t.Fatal(err)
	}

	// A relay offer from a controller: the answer plus binary frames
	// must come back through the pipe.
	ctrlID := "abababababababababababababababab" // 32 hex chars
	if err := server.WriteEnvelope(&signaling.Envelope{
		V:    signaling.ProtoVersion,
		Type: signaling.TypeOffer,
		From: ctrlID,
		Payload: signaling.MustPayload(signaling.OfferPayload{
			Password: "pw", Transport: signaling.TransportRelay,
		}),
	}); err != nil {
		t.Fatal(err)
	}

	// Answer first (JSON), then binary media frames.
	deadline := time.After(10 * time.Second)
	answered := false
	for {
		var m *signaling.Message
		select {
		case m = <-server.in:
		case <-deadline:
			t.Fatal("no answer or binary frames")
		}
		if !m.Binary {
			if m.Env.Type == signaling.TypeAnswer {
				answered = true
			}
			continue
		}
		if !answered {
			t.Fatal("binary frames before the answer envelope")
		}
		peer, chunk, err := signaling.DecodeBinaryRelay(m.Data)
		if err != nil {
			t.Fatalf("bad binary frame: %v", err)
		}
		if peer != ctrlID {
			t.Fatalf("frame header carries %q, want controller %q", peer, ctrlID)
		}
		if len(chunk) == 0 {
			t.Fatal("empty chunk")
		}
		return // got at least one correctly addressed binary media frame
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

// TestClientSessionReportCapability: with the welcome "reports"
// capability set, a finished relay session comes back as a "report"
// envelope addressed to nobody; without it the manager's report is
// swallowed (an old hub would drop the connection on an unknown type).
func TestClientSessionReportCapability(t *testing.T) {
	for _, tc := range []struct {
		name       string
		capability bool
		wantReport bool
	}{
		{"hub reports", true, true},
		{"legacy hub", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := identity.Generate("report-host")
			if err != nil {
				t.Fatal(err)
			}
			hash, err := passcred.Hash("pw")
			if err != nil {
				t.Fatal(err)
			}
			mgr := session.NewManager(session.Config{
				PasswordHash: hash,
				Source:       &imgSource{},
				Mode:         signaling.ModeManaged,
				DeviceID:     id.DeviceID,
			})
			agent, server := newPipe()
			c := New(Options{ServerURL: "ws://unused/ws", Identity: id, Dialer: stubDialer{conn: agent}, Manager: mgr})

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			errCh := make(chan error, 1)
			go func() { errCh <- c.session(ctx) }()

			_ = mustRecv(t, server.in).Env // hello
			if err := server.WriteEnvelope(&signaling.Envelope{
				V:    signaling.ProtoVersion,
				Type: signaling.TypeWelcome,
				Payload: signaling.MustPayload(signaling.WelcomePayload{
					DeviceID: id.DeviceID, Proto: 2, Server: "openrelay/test",
					ICE: []signaling.ICEServer{}, Reports: tc.capability,
				}),
			}); err != nil {
				t.Fatal(err)
			}

			ctrlID := "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
			if err := server.WriteEnvelope(&signaling.Envelope{
				V:    signaling.ProtoVersion,
				Type: signaling.TypeOffer,
				From: ctrlID,
				Payload: signaling.MustPayload(signaling.OfferPayload{
					Password: "pw", Transport: signaling.TransportRelay,
				}),
			}); err != nil {
				t.Fatal(err)
			}
			// Wait for the answer (session is now active), then end it —
			// the report fires on close.
			deadline := time.After(10 * time.Second)
			for {
				m := <-server.in
				if !m.Binary && m.Env.Type == signaling.TypeAnswer {
					break
				}
				if m.Binary {
					continue
				}
			}
			_ = deadline
			mgr.Drop(ctrlID)

			if !tc.wantReport {
				// No report may arrive; give the async path a beat.
				select {
				case m := <-server.in:
					if !m.Binary && m.Env.Type == signaling.TypeReport {
						t.Fatal("report sent to a hub without the capability")
					}
				case <-time.After(500 * time.Millisecond):
				}
				return
			}
			for {
				var m *signaling.Message
				select {
				case m = <-server.in:
				case <-time.After(3 * time.Second):
					t.Fatal("no report envelope")
				}
				if m.Binary {
					continue // media frames still flowing
				}
				if m.Env.Type == signaling.TypeReport {
					var rp signaling.SessionReportPayload
					if err := signaling.DecodePayload(m.Env, &rp); err != nil {
						t.Fatalf("bad report payload: %v", err)
					}
					if rp.Kind != signaling.ReportKind || rp.Device != id.DeviceID ||
						rp.Controller != ctrlID || rp.Transport != signaling.TransportRelay {
						t.Fatalf("report mismatch: %+v", rp)
					}
					return
				}
			}
		})
	}
}
