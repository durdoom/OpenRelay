package signaling

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"openrelay/internal/metrics"
	"openrelay/internal/version"
)

var (
	testHostID = strings.Repeat("a", 32)
	testCtrlID = strings.Repeat("b", 32)
	testPeerID = strings.Repeat("c", 32)
)

// fakeConn is a scriptable Conn for hub tests: pre-scripted reads via queue,
// later reads via feed, all writes land in out.
type fakeConn struct {
	mu        sync.Mutex
	queue     []*Envelope
	deadline  time.Time
	feed      chan *Envelope
	out       chan *Envelope
	closed    chan struct{}
	closeOnce sync.Once
}

func newFakeConn() *fakeConn {
	return &fakeConn{
		feed:   make(chan *Envelope, 32),
		out:    make(chan *Envelope, 64),
		closed: make(chan struct{}),
	}
}

func (f *fakeConn) ReadEnvelope() (*Envelope, error) {
	f.mu.Lock()
	if len(f.queue) > 0 {
		env := f.queue[0]
		f.queue = f.queue[1:]
		f.mu.Unlock()
		return env, nil
	}
	deadline := f.deadline
	f.mu.Unlock()

	var timer <-chan time.Time
	if !deadline.IsZero() {
		timer = time.After(time.Until(deadline))
	}
	select {
	case env := <-f.feed:
		return env, nil
	case <-timer:
		return nil, os.ErrDeadlineExceeded
	case <-f.closed:
		return nil, errors.New("connection closed")
	}
}

func (f *fakeConn) WriteEnvelope(e *Envelope) error {
	select {
	case f.out <- e:
		return nil
	case <-f.closed:
		return errors.New("connection closed")
	}
}

func (f *fakeConn) SetReadDeadline(t time.Time) error {
	f.mu.Lock()
	f.deadline = t
	f.mu.Unlock()
	return nil
}

func (f *fakeConn) Close() error {
	f.closeOnce.Do(func() { close(f.closed) })
	return nil
}

func newTestHub(t *testing.T) (*Hub, *metrics.Metrics) {
	t.Helper()
	met := metrics.New()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewHub(nil, met, log), met
}

func helloEnv(role, id string) *Envelope {
	return &Envelope{
		V:    ProtoVersion,
		Type: TypeHello,
		Payload: MustPayload(HelloPayload{
			Role:     role,
			DeviceID: id,
			Name:     "n-" + id[:4],
			Platform: "test",
			Proto:    ProtoVersion,
		}),
	}
}

func recvEnvelope(t *testing.T, f *fakeConn) *Envelope {
	t.Helper()
	select {
	case env := <-f.out:
		return env
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for envelope")
		return nil
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}

func TestHubHelloWelcome(t *testing.T) {
	hub, _ := newTestHub(t)
	fc := newFakeConn()
	fc.queue = []*Envelope{helloEnv(RoleHost, testHostID)}

	done := make(chan struct{})
	go func() {
		hub.HandleConn(context.Background(), fc)
		close(done)
	}()

	w := recvEnvelope(t, fc)
	if w.Type != TypeWelcome {
		t.Fatalf("expected welcome, got %q", w.Type)
	}
	var wp WelcomePayload
	if err := DecodePayload(w, &wp); err != nil {
		t.Fatalf("decode welcome: %v", err)
	}
	if wp.DeviceID != testHostID {
		t.Fatalf("welcome must echo device id, got %q", wp.DeviceID)
	}
	if wp.Server != "openrelay/"+version.String() {
		t.Fatalf("welcome server %q", wp.Server)
	}
	if len(wp.ICE) != 0 {
		t.Fatalf("M0 welcome must carry no ICE servers, got %d", len(wp.ICE))
	}

	waitFor(t, func() bool { return hub.lookup(testHostID) != nil })

	_ = fc.Close() // session must end and unregister
	<-done
	waitFor(t, func() bool { return hub.lookup(testHostID) == nil })
}

func TestHubRelayHostToController(t *testing.T) {
	hub, met := newTestHub(t)

	host := newFakeConn()
	host.queue = []*Envelope{helloEnv(RoleHost, testHostID)}
	ctrl := newFakeConn()
	ctrl.queue = []*Envelope{helloEnv(RoleController, testCtrlID)}

	go hub.HandleConn(context.Background(), host)
	go hub.HandleConn(context.Background(), ctrl)

	recvEnvelope(t, host) // welcome
	recvEnvelope(t, ctrl) // welcome
	waitFor(t, func() bool {
		return hub.lookup(testHostID) != nil && hub.lookup(testCtrlID) != nil
	})

	payload := MustPayload(map[string]string{"sdp": "fake-sdp"})
	host.feed <- &Envelope{V: ProtoVersion, Type: TypeOffer, To: testCtrlID, Payload: payload}

	got := recvEnvelope(t, ctrl)
	if got.Type != TypeOffer || got.From != testHostID {
		t.Fatalf("bad relayed envelope: %+v", got)
	}
	if string(got.Payload) != string(payload) {
		t.Fatal("payload must be relayed verbatim")
	}
	if met.Snapshot().Messages.RelayedTotal != 1 {
		t.Fatalf("relayed counter = %d", met.Snapshot().Messages.RelayedTotal)
	}

	_ = host.Close()
	_ = ctrl.Close()
}

func TestHubPeerOffline(t *testing.T) {
	hub, met := newTestHub(t)
	host := newFakeConn()
	host.queue = []*Envelope{helloEnv(RoleHost, testHostID)}
	go hub.HandleConn(context.Background(), host)
	recvEnvelope(t, host)
	waitFor(t, func() bool { return hub.lookup(testHostID) != nil })

	host.feed <- &Envelope{V: ProtoVersion, Type: TypeICE, To: testPeerID}
	got := recvEnvelope(t, host)
	if got.Type != TypeError {
		t.Fatalf("expected error, got %q", got.Type)
	}
	var ep ErrorPayload
	if err := DecodePayload(got, &ep); err != nil || ep.Code != CodePeerOffline {
		t.Fatalf("expected peer-offline, got %+v (err %v)", ep, err)
	}
	if met.Snapshot().Messages.RelayErrorsTotal != 1 {
		t.Fatal("relay error must be counted")
	}

	_ = host.Close()
}

func TestHubUnknownTypeRejected(t *testing.T) {
	hub, _ := newTestHub(t)
	host := newFakeConn()
	host.queue = []*Envelope{helloEnv(RoleHost, testHostID)}
	go hub.HandleConn(context.Background(), host)
	recvEnvelope(t, host)
	waitFor(t, func() bool { return hub.lookup(testHostID) != nil })

	host.feed <- &Envelope{V: ProtoVersion, Type: "bogus"}
	got := recvEnvelope(t, host)
	var ep ErrorPayload
	if err := DecodePayload(got, &ep); err != nil || ep.Code != CodeUnknownType {
		t.Fatalf("expected unknown-type, got %+v (err %v)", ep, err)
	}

	_ = host.Close()
}

func TestHubSecondHelloRejected(t *testing.T) {
	hub, _ := newTestHub(t)
	host := newFakeConn()
	host.queue = []*Envelope{helloEnv(RoleHost, testHostID)}
	go hub.HandleConn(context.Background(), host)
	recvEnvelope(t, host)
	waitFor(t, func() bool { return hub.lookup(testHostID) != nil })

	host.feed <- helloEnv(RoleHost, testHostID)
	got := recvEnvelope(t, host)
	var ep ErrorPayload
	if err := DecodePayload(got, &ep); err != nil || ep.Code != CodeBadPayload {
		t.Fatalf("expected bad-payload, got %+v (err %v)", ep, err)
	}

	_ = host.Close()
}

func TestHubUnsupportedVersion(t *testing.T) {
	hub, _ := newTestHub(t)
	fc := newFakeConn()
	fc.queue = []*Envelope{{
		V:       99,
		Type:    TypeHello,
		Payload: MustPayload(HelloPayload{Role: RoleHost, DeviceID: testHostID, Proto: ProtoVersion}),
	}}
	go hub.HandleConn(context.Background(), fc)

	got := recvEnvelope(t, fc)
	var ep ErrorPayload
	if err := DecodePayload(got, &ep); err != nil || ep.Code != CodeUnsupportedVersion {
		t.Fatalf("expected unsupported-version, got %+v (err %v)", ep, err)
	}
	if hub.lookup(testHostID) != nil {
		t.Fatal("session must not be registered on version mismatch")
	}

	_ = fc.Close()
}

func TestHubHelloTimeout(t *testing.T) {
	hub, _ := newTestHub(t)
	old := HelloTimeout
	HelloTimeout = 50 * time.Millisecond
	t.Cleanup(func() { HelloTimeout = old })

	fc := newFakeConn() // no queued hello: read blocks until the deadline fires
	go hub.HandleConn(context.Background(), fc)

	select {
	case <-fc.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("hub must close the connection after the hello timeout")
	}
	if hub.lookup(testHostID) != nil {
		t.Fatal("session must not be registered after timeout")
	}
}

func TestHubDeviceConflictReplacesSession(t *testing.T) {
	hub, _ := newTestHub(t)

	a := newFakeConn()
	a.queue = []*Envelope{helloEnv(RoleHost, testHostID)}
	b := newFakeConn()
	b.queue = []*Envelope{helloEnv(RoleHost, testHostID)}

	go hub.HandleConn(context.Background(), a)
	recvEnvelope(t, a)
	waitFor(t, func() bool { return hub.lookup(testHostID) != nil })

	go hub.HandleConn(context.Background(), b)
	recvEnvelope(t, b) // welcome for the new session

	waitFor(t, func() bool {
		select {
		case <-a.closed:
			return true
		default:
			return false
		}
	})
	waitFor(t, func() bool {
		s := hub.lookup(testHostID)
		return s != nil && s.conn == b
	})

	_ = b.Close()
}
