package mobile

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"openrelay/agent/identity"
	"openrelay/internal/signaling"
)

// pipeConn is an in-memory signaling.Conn (same shape as the agent
// client tests): writes land in the peer's inbox. Binary frames carry
// through the same channel.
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

// dialerFunc connects the host to a pre-built pipe end.
type dialerFunc func(ctx context.Context, url string) (signaling.Conn, error)

func (f dialerFunc) Dial(ctx context.Context, url string) (signaling.Conn, error) {
	return f(ctx, url)
}

// testListener collects host events.
type testListener struct {
	mu       sync.Mutex
	status   []string
	requests []string // nonces
	sharing  []bool
}

func (l *testListener) OnStatus(state string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.status = append(l.status, state)
}

func (l *testListener) OnShareRequested(nonce, from string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.requests = append(l.requests, nonce)
}

func (l *testListener) OnSharingChanged(active bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sharing = append(l.sharing, active)
}

func (l *testListener) lastRequest() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.requests) == 0 {
		return ""
	}
	return l.requests[len(l.requests)-1]
}

// lastStatus returns the newest status event ("" for none).
func (l *testListener) lastStatus() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.status) == 0 {
		return ""
	}
	return l.status[len(l.status)-1]
}

func (l *testListener) sharingChanges() []bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]bool(nil), l.sharing...)
}

// newTestHost builds a host wired to the server end of a pipe, with a
// temp state dir.
func newTestHost(t *testing.T, serverConn *pipeConn) (*Host, *testListener) {
	t.Helper()
	dir := t.TempDir()
	h, err := newHost("ws://test/ws", dir, "test-phone", slog.Default(), dialerFunc(
		func(context.Context, string) (signaling.Conn, error) { return serverConn, nil },
	))
	if err != nil {
		t.Fatalf("newHost: %v", err)
	}
	l := &testListener{}
	h.SetEventListener(l)
	return h, l
}

// mustRead reads one envelope from the server side with a timeout.
func mustRead(t *testing.T, conn *pipeConn) *signaling.Envelope {
	t.Helper()
	select {
	case m := <-conn.in:
		return m.Env
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for server envelope")
		return nil
	}
}

// mustReadType reads until an envelope of the wanted type arrives
// (skipping anything queued earlier, e.g. the hello).
func mustReadType(t *testing.T, conn *pipeConn, typ string) *signaling.Envelope {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case m := <-conn.in:
			if m.Env != nil && m.Env.Type == typ {
				return m.Env
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %q envelope", typ)
			return nil
		}
	}
}

// offerEnvelope builds a controller offer with the given password.
func offerEnvelope(from, password string) *signaling.Envelope {
	return &signaling.Envelope{
		V:    signaling.ProtoVersion,
		Type: signaling.TypeOffer,
		From: from,
		Payload: signaling.MustPayload(signaling.OfferPayload{
			SDP:      "v=0 fake offer",
			Password: password,
		}),
	}
}

func TestHostHandshakeTOFUAndOfferConsent(t *testing.T) {
	server, hostEnd := newPipe()
	h, l := newTestHost(t, hostEnd)
	if err := h.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop()

	// 1. hello arrives with android platform, assisted mode, valid key binding.
	hello := mustRead(t, server)
	if hello.Type != signaling.TypeHello {
		t.Fatalf("type %q, want hello", hello.Type)
	}
	var hp signaling.HelloPayload
	if err := signaling.DecodePayload(hello, &hp); err != nil {
		t.Fatalf("hello payload: %v", err)
	}
	if hp.Platform != "android" {
		t.Fatalf("platform %q, want android", hp.Platform)
	}
	if hp.Mode != signaling.ModeAssisted {
		t.Fatalf("mode %q, want assisted (ADR-006 §4)", hp.Mode)
	}
	if err := signaling.ValidateHello(&hp); err != nil {
		t.Fatalf("hello validation: %v", err)
	}

	// 2. welcome without challenge (TOFU first use).
	_ = server.WriteEnvelope(&signaling.Envelope{
		V:    signaling.ProtoVersion,
		Type: signaling.TypeWelcome,
		Payload: signaling.MustPayload(signaling.WelcomePayload{
			DeviceID: hp.DeviceID,
			Proto:    signaling.ProtoVersion,
			Server:   "openrelay/test",
		}),
	})
	waitFor(t, func() bool { return l.lastStatus() == StatusOnline })

	// 3. offer arrives → consent prompt → accept + SetSharing.
	_ = server.WriteEnvelope(offerEnvelope("ctrl-1", "wrong-password"))
	waitFor(t, func() bool { return l.lastRequest() != "" })
	nonce := l.lastRequest()
	h.SetSharing(true, false)
	h.GrantConsent(nonce)

	// 4. the host answers: session-denied (bad-password proves the offer
	// reached the shared session manager and was verified there).
	env := mustRead(t, server)
	if env.Type != signaling.TypeCtrl || env.To != "ctrl-1" {
		t.Fatalf("reply %q to %q", env.Type, env.To)
	}
	var cp signaling.CtrlPayload
	if err := signaling.DecodePayload(env, &cp); err != nil {
		t.Fatalf("ctrl payload: %v", err)
	}
	if cp.Event != signaling.CtrlEventSessionDenied || cp.Reason != "bad-password" {
		t.Fatalf("ctrl = %+v, want session-denied/bad-password", cp)
	}

	// 5. sharing transitioned on and stays on after the failed offer.
	changes := l.sharingChanges()
	if len(changes) == 0 || !changes[0] {
		t.Fatalf("sharing changes = %v", changes)
	}
}

func TestHostDeclinedOffer(t *testing.T) {
	server, hostEnd := newPipe()
	h, l := newTestHost(t, hostEnd)
	if err := h.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop()

	_ = server.WriteEnvelope(&signaling.Envelope{
		V:       signaling.ProtoVersion,
		Type:    signaling.TypeWelcome,
		Payload: signaling.MustPayload(signaling.WelcomePayload{DeviceID: h.DeviceID(), Proto: signaling.ProtoVersion}),
	})
	waitFor(t, func() bool { return l.lastStatus() == StatusOnline })

	_ = server.WriteEnvelope(offerEnvelope("ctrl-1", "whatever"))
	waitFor(t, func() bool { return l.lastRequest() != "" })
	h.DenyConsent(l.lastRequest())

	env := mustReadType(t, server, signaling.TypeCtrl)
	var cp signaling.CtrlPayload
	if err := signaling.DecodePayload(env, &cp); err != nil {
		t.Fatalf("ctrl payload: %v", err)
	}
	if cp.Event != signaling.CtrlEventSessionDenied || cp.Reason != "declined" {
		t.Fatalf("ctrl = %+v, want session-denied/declined", cp)
	}
	if changes := l.sharingChanges(); len(changes) != 0 {
		t.Fatalf("sharing changes = %v, want none", changes)
	}
}

func TestHostConsentTimeout(t *testing.T) {
	old := consentTimeout
	consentTimeout = 50 * time.Millisecond
	defer func() { consentTimeout = old }()

	server, hostEnd := newPipe()
	h, l := newTestHost(t, hostEnd)
	if err := h.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop()

	_ = server.WriteEnvelope(&signaling.Envelope{
		V:       signaling.ProtoVersion,
		Type:    signaling.TypeWelcome,
		Payload: signaling.MustPayload(signaling.WelcomePayload{DeviceID: h.DeviceID(), Proto: signaling.ProtoVersion}),
	})
	waitFor(t, func() bool { return l.lastStatus() == StatusOnline })

	_ = server.WriteEnvelope(offerEnvelope("ctrl-1", "whatever"))
	env := mustReadType(t, server, signaling.TypeCtrl)
	var cp signaling.CtrlPayload
	if err := signaling.DecodePayload(env, &cp); err != nil {
		t.Fatalf("ctrl payload: %v", err)
	}
	if cp.Reason != "declined" {
		t.Fatalf("reason %q, want declined (timeout path)", cp.Reason)
	}
}

func TestHostChallengeAuth(t *testing.T) {
	server, hostEnd := newPipe()
	h, _ := newTestHost(t, hostEnd)
	if err := h.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop()

	hello := mustRead(t, server)
	var hp signaling.HelloPayload
	if err := signaling.DecodePayload(hello, &hp); err != nil {
		t.Fatal(err)
	}
	challenge := "aabbccddeeff00112233445566778899aabbccddeeff00112233445566778899"
	_ = server.WriteEnvelope(&signaling.Envelope{
		V:    signaling.ProtoVersion,
		Type: signaling.TypeWelcome,
		Payload: signaling.MustPayload(signaling.WelcomePayload{
			DeviceID:  hp.DeviceID,
			Proto:     signaling.ProtoVersion,
			Challenge: challenge,
		}),
	})

	// The host must answer with a valid Ed25519 signature over the
	// exact ADR-005 auth message.
	auth := mustRead(t, server)
	if auth.Type != signaling.TypeAuth {
		t.Fatalf("type %q, want auth", auth.Type)
	}
	var ap signaling.AuthPayload
	if err := signaling.DecodePayload(auth, &ap); err != nil {
		t.Fatal(err)
	}
	if ap.Nonce != challenge {
		t.Fatalf("nonce %q, want the challenge", ap.Nonce)
	}
	sig, err := base64.StdEncoding.DecodeString(ap.Sig)
	if err != nil {
		t.Fatalf("sig: %v", err)
	}
	pub, err := h.id.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	msg := signaling.AuthMessage(hp.DeviceID, challenge)
	if !ed25519.Verify(pub, msg, sig) {
		t.Fatal("auth signature invalid")
	}
}

func TestHostByeEndsSharing(t *testing.T) {
	server, hostEnd := newPipe()
	h, l := newTestHost(t, hostEnd)
	if err := h.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer h.Stop()

	_ = server.WriteEnvelope(&signaling.Envelope{
		V:       signaling.ProtoVersion,
		Type:    signaling.TypeWelcome,
		Payload: signaling.MustPayload(signaling.WelcomePayload{DeviceID: h.DeviceID(), Proto: signaling.ProtoVersion}),
	})
	waitFor(t, func() bool { return l.lastStatus() == StatusOnline })

	// Arm sharing, then receive the controller bye.
	h.SetSharing(true, true)
	if changes := l.sharingChanges(); len(changes) != 1 || !changes[0] {
		t.Fatalf("sharing changes = %v", changes)
	}
	_ = server.WriteEnvelope(&signaling.Envelope{
		V:       signaling.ProtoVersion,
		Type:    signaling.TypeBye,
		From:    "ctrl-1",
		Payload: signaling.MustPayload(map[string]string{}),
	})
	waitFor(t, func() bool {
		c := l.sharingChanges()
		return len(c) == 2 && !c[1]
	})
}

func TestHostFrameWithoutSharingRejected(t *testing.T) {
	_, hostEnd := newPipe()
	h, _ := newTestHost(t, hostEnd)
	if err := h.Frame(100, 100, 400, 4, make([]byte, 40000)); err == nil {
		t.Fatal("frame accepted while not sharing")
	}
}

func TestHostIdentityAndCredentials(t *testing.T) {
	_, hostEnd := newPipe()
	h, _ := newTestHost(t, hostEnd)
	if len(h.DeviceID()) != 32 {
		t.Fatalf("device id %q", h.DeviceID())
	}
	if h.DeviceName() != "test-phone" {
		t.Fatalf("name %q", h.DeviceName())
	}
	if h.Password() == "" {
		t.Fatal("empty device password")
	}
	if h.CoreVersion() == "" {
		t.Fatal("empty core version")
	}
}

func TestHostDoubleStart(t *testing.T) {
	_, hostEnd := newPipe()
	h, _ := newTestHost(t, hostEnd)
	if err := h.Start(); err != nil {
		t.Fatal(err)
	}
	defer h.Stop()
	if err := h.Start(); err == nil {
		t.Fatal("double start accepted")
	}
}

// TestHelloPayloadJSONShape pins the wire fields the server validates.
func TestHelloPayloadJSONShape(t *testing.T) {
	id, err := identity.Generate("x")
	if err != nil {
		t.Fatal(err)
	}
	pub, err := id.PublicKeyBase64()
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(signaling.HelloPayload{
		Role: signaling.RoleHost, DeviceID: id.DeviceID, Name: "x",
		Platform: "android", Mode: signaling.ModeAssisted, PubKey: pub, Proto: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"role", "device_id", "platform", "mode", "pubkey", "proto"} {
		if _, ok := m[key]; !ok {
			t.Fatalf("hello JSON missing %q: %s", key, b)
		}
	}
}

// waitFor polls cond until true or the deadline passes.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not reached within deadline")
}
