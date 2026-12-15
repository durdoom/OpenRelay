package signaling

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"openrelay/internal/metrics"
	"openrelay/internal/version"
)

// Fixed test identities: device ids are derived from the keys (the binding
// ValidateHello enforces), so the ids are stable across runs.
var (
	hostKey, ctrlKey, peerKey          ed25519.PrivateKey
	testHostID, testCtrlID, testPeerID string
)

func init() {
	hostKey, testHostID = mustIdentity(0xa1)
	ctrlKey, testCtrlID = mustIdentity(0xb2)
	peerKey, testPeerID = mustIdentity(0xc3)
}

func mustIdentity(seed byte) (ed25519.PrivateKey, string) {
	priv := ed25519.NewKeyFromSeed([]byte{
		seed, seed, seed, seed, seed, seed, seed, seed,
		seed, seed, seed, seed, seed, seed, seed, seed,
		seed, seed, seed, seed, seed, seed, seed, seed,
		seed, seed, seed, seed, seed, seed, seed, seed,
	})
	sum := sha256.Sum256(priv.Public().(ed25519.PublicKey))
	return priv, hex.EncodeToString(sum[:16])
}

func pubB64(k ed25519.PrivateKey) string {
	return base64.StdEncoding.EncodeToString(k.Public().(ed25519.PublicKey))
}

// fakeRegistry is a store-backed HostRegistry for hub tests.
type fakeRegistry struct {
	mu      sync.Mutex
	keys    map[string][]byte
	upserts []string
	wolMACs map[string]string // device id -> advertised mac
}

func newFakeRegistry() *fakeRegistry {
	return &fakeRegistry{keys: map[string][]byte{}, wolMACs: map[string]string{}}
}

func (f *fakeRegistry) UpsertHost(_ context.Context, id, _, _, _, wolMAC string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upserts = append(f.upserts, id)
	f.wolMACs[id] = wolMAC
	return nil
}

func (f *fakeRegistry) DevicePubKey(_ context.Context, id string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.keys[id], nil
}

func (f *fakeRegistry) SetDevicePubKey(_ context.Context, id string, pub []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]byte, len(pub))
	copy(cp, pub)
	f.keys[id] = cp
	return nil
}

func (f *fakeRegistry) hasUpsert(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range f.upserts {
		if u == id {
			return true
		}
	}
	return false
}

// fakeConn is a scriptable Conn for hub tests: pre-scripted reads via queue,
// later reads via feed, all writes land in out (envelopes) or binOut
// (binary frames).
type fakeConn struct {
	mu        sync.Mutex
	queue     []*Message
	deadline  time.Time
	feed      chan *Message
	out       chan *Envelope
	binOut    chan []byte
	closed    chan struct{}
	closeOnce sync.Once
}

func newFakeConn() *fakeConn {
	return &fakeConn{
		feed:   make(chan *Message, 32),
		out:    make(chan *Envelope, 64),
		binOut: make(chan []byte, 64),
		closed: make(chan struct{}),
	}
}

// queueEnvelope scripts one envelope read.
func (f *fakeConn) queueEnvelope(envs ...*Envelope) {
	for _, e := range envs {
		f.queue = append(f.queue, &Message{Env: e})
	}
}

func (f *fakeConn) Read() (*Message, error) {
	f.mu.Lock()
	if len(f.queue) > 0 {
		m := f.queue[0]
		f.queue = f.queue[1:]
		f.mu.Unlock()
		return m, nil
	}
	deadline := f.deadline
	f.mu.Unlock()

	var timer <-chan time.Time
	if !deadline.IsZero() {
		timer = time.After(time.Until(deadline))
	}
	select {
	case m := <-f.feed:
		return m, nil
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

func (f *fakeConn) WriteBinary(b []byte) error {
	select {
	case f.binOut <- b:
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
	hp := HelloPayload{
		Role:     role,
		DeviceID: id,
		Name:     "n-" + id[:4],
		Platform: "test",
		Proto:    ProtoVersion,
	}
	if role == RoleHost {
		switch id {
		case testPeerID:
			hp.PubKey = pubB64(peerKey)
		default:
			hp.PubKey = pubB64(hostKey)
		}
	}
	return &Envelope{
		V:       ProtoVersion,
		Type:    TypeHello,
		Payload: MustPayload(hp),
	}
}

// authEnv signs a challenge the way the agent client does.
func authEnv(deviceID, challenge string, key ed25519.PrivateKey) *Envelope {
	sig := ed25519.Sign(key, AuthMessage(deviceID, challenge))
	return &Envelope{
		V:    ProtoVersion,
		Type: TypeAuth,
		Payload: MustPayload(AuthPayload{
			Nonce: challenge,
			Sig:   base64.StdEncoding.EncodeToString(sig),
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
	fc.queueEnvelope(helloEnv(RoleHost, testHostID))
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
	host.queueEnvelope(helloEnv(RoleHost, testHostID))
	ctrl := newFakeConn()
	ctrl.queueEnvelope(helloEnv(RoleController, testCtrlID))
	go hub.HandleConn(context.Background(), host)
	go hub.HandleConn(context.Background(), ctrl)

	recvEnvelope(t, host) // welcome
	recvEnvelope(t, ctrl) // welcome
	waitFor(t, func() bool {
		return hub.lookup(testHostID) != nil && hub.lookup(testCtrlID) != nil
	})

	payload := MustPayload(map[string]string{"sdp": "fake-sdp"})
	host.feed <- &Message{Env: &Envelope{V: ProtoVersion, Type: TypeOffer, To: testCtrlID, Payload: payload}}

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

// registerPair brings a host and a controller online on the hub and
// waits until both are routed.
func registerPair(t *testing.T, hub *Hub) (host, ctrl *fakeConn) {
	t.Helper()
	host = newFakeConn()
	host.queueEnvelope(helloEnv(RoleHost, testHostID))
	ctrl = newFakeConn()
	ctrl.queueEnvelope(helloEnv(RoleController, testCtrlID))
	go hub.HandleConn(context.Background(), host)
	go hub.HandleConn(context.Background(), ctrl)
	recvEnvelope(t, host) // welcome
	recvEnvelope(t, ctrl) // welcome
	waitFor(t, func() bool {
		return hub.lookup(testHostID) != nil && hub.lookup(testCtrlID) != nil
	})
	return host, ctrl
}

func TestHubDeviceSessionTracking(t *testing.T) {
	hub, _ := newTestHub(t)
	host, ctrl := registerPair(t, hub)

	// No offer yet: no session.
	if _, ok := hub.DeviceSession(testHostID); ok {
		t.Fatal("no session before an offer")
	}

	// A controller offer (relay transport) starts the session view.
	op := OfferPayload{SDP: "fake", Transport: "relay"}
	ctrl.feed <- &Message{Env: &Envelope{V: ProtoVersion, Type: TypeOffer, To: testHostID, Payload: MustPayload(op)}}
	got := recvEnvelope(t, host)
	if got.Type != TypeOffer {
		t.Fatalf("expected relayed offer, got %q", got.Type)
	}
	waitFor(t, func() bool {
		si, ok := hub.DeviceSession(testHostID)
		return ok && si.Controller == testCtrlID && si.Transport == "relay"
	})
	si, _ := hub.DeviceSession(testHostID)
	if si.Started.IsZero() || si.Bytes != 0 {
		t.Fatalf("bad session info: %+v", si)
	}

	// Host-sent binary media frames count toward the session bytes;
	// tunnel frames (flags 1) do not.
	media, _ := EncodeBinaryRelay(testCtrlID, []byte("frame-bytes"))
	host.feed <- &Message{Binary: true, Data: media}
	select {
	case <-ctrl.binOut:
	case <-time.After(2 * time.Second):
		t.Fatal("no media frame forwarded")
	}
	tunneled, _ := EncodeChanRelay(testCtrlID, "t", []byte("tun"))
	host.feed <- &Message{Binary: true, Data: tunneled}
	select {
	case <-ctrl.binOut:
	case <-time.After(2 * time.Second):
		t.Fatal("no tunnel frame forwarded")
	}
	waitFor(t, func() bool {
		si, _ := hub.DeviceSession(testHostID)
		return si.Bytes == int64(len(media))
	})

	// The controller's bye ends the session.
	ctrl.feed <- &Message{Env: &Envelope{V: ProtoVersion, Type: TypeBye, To: testHostID}}
	recvEnvelope(t, host) // bye relayed
	waitFor(t, func() bool {
		_, ok := hub.DeviceSession(testHostID)
		return !ok
	})

	// A host ctrl session-ended also clears it (host-initiated end).
	op2 := OfferPayload{SDP: "fake", Transport: "p2p"}
	ctrl.feed <- &Message{Env: &Envelope{V: ProtoVersion, Type: TypeOffer, To: testHostID, Payload: MustPayload(op2)}}
	recvEnvelope(t, host)
	waitFor(t, func() bool {
		_, ok := hub.DeviceSession(testHostID)
		return ok
	})
	host.feed <- &Message{Env: &Envelope{V: ProtoVersion, Type: TypeCtrl, To: testCtrlID, Payload: MustPayload(CtrlPayload{Event: CtrlEventSessionEnded, Reason: "idle"})}}
	waitFor(t, func() bool {
		_, ok := hub.DeviceSession(testHostID)
		return !ok
	})

	// Disconnecting the controller clears its session too.
	ctrl2 := newFakeConn()
	ctrl2.queueEnvelope(helloEnv(RoleController, testCtrlID))
	go hub.HandleConn(context.Background(), ctrl2)
	recvEnvelope(t, ctrl2)
	waitFor(t, func() bool { return hub.lookup(testCtrlID) != nil })
	op3 := OfferPayload{SDP: "fake", Transport: "relay"}
	ctrl2.feed <- &Message{Env: &Envelope{V: ProtoVersion, Type: TypeOffer, To: testHostID, Payload: MustPayload(op3)}}
	recvEnvelope(t, host)
	waitFor(t, func() bool {
		_, ok := hub.DeviceSession(testHostID)
		return ok
	})
	_ = ctrl2.Close()
	waitFor(t, func() bool {
		_, ok := hub.DeviceSession(testHostID)
		return !ok
	})

	_ = host.Close()
}

func TestHubKickSession(t *testing.T) {
	hub, _ := newTestHub(t)
	host, ctrl := registerPair(t, hub)

	// No session: kick is a no-op.
	if hub.KickSession(testHostID) {
		t.Fatal("kick without a session must report false")
	}

	// With a session: the host gets the ctrl kick envelope, the view
	// clears at once.
	op := OfferPayload{SDP: "fake", Transport: "relay"}
	ctrl.feed <- &Message{Env: &Envelope{V: ProtoVersion, Type: TypeOffer, To: testHostID, Payload: MustPayload(op)}}
	recvEnvelope(t, host)
	waitFor(t, func() bool {
		_, ok := hub.DeviceSession(testHostID)
		return ok
	})
	if !hub.KickSession(testHostID) {
		t.Fatal("kick with a session must report true")
	}
	got := recvEnvelope(t, host)
	if got.Type != TypeCtrl {
		t.Fatalf("expected ctrl kick, got %q", got.Type)
	}
	var cp CtrlPayload
	if err := DecodePayload(got, &cp); err != nil || cp.Event != CtrlEventKickSession {
		t.Fatalf("bad kick envelope: %+v err %v", cp, err)
	}
	if cp.Reason != "kicked by admin" {
		t.Fatalf("kick reason %q", cp.Reason)
	}
	if _, ok := hub.DeviceSession(testHostID); ok {
		t.Fatal("kick must clear the session view")
	}

	// Second kick: nothing left.
	if hub.KickSession(testHostID) {
		t.Fatal("double kick must report false")
	}

	_ = host.Close()
	_ = ctrl.Close()
}

func TestHubKickSessionOfflineDevice(t *testing.T) {
	hub, _ := newTestHub(t)
	if hub.KickSession("nobody-here") {
		t.Fatal("kick of an unconnected device must report false")
	}
}

// helloV1 is a protocol-1 hello: old agent build (no binary framing).
func helloV1(role, id string) *Envelope {
	env := helloEnv(role, id)
	env.V = 1
	var hp HelloPayload
	if err := DecodePayload(env, &hp); err != nil {
		panic(err)
	}
	hp.Proto = 1
	env.Payload = MustPayload(hp)
	return env
}

func TestHubBinaryRelayV2ToV2(t *testing.T) {
	hub, met := newTestHub(t)

	host := newFakeConn()
	host.queueEnvelope(helloEnv(RoleHost, testHostID))
	ctrl := newFakeConn()
	ctrl.queueEnvelope(helloEnv(RoleController, testCtrlID))
	go hub.HandleConn(context.Background(), host)
	go hub.HandleConn(context.Background(), ctrl)

	recvEnvelope(t, host) // welcome
	recvEnvelope(t, ctrl)
	waitFor(t, func() bool {
		return hub.lookup(testHostID) != nil && hub.lookup(testCtrlID) != nil
	})

	payload := []byte("raw-chunk-bytes-\x00\x01\xff")
	frame, err := EncodeBinaryRelay(testCtrlID, payload)
	if err != nil {
		t.Fatal(err)
	}
	host.feed <- &Message{Binary: true, Data: frame}

	// The controller receives a binary frame with the header rewritten
	// to the sender's id and the payload untouched.
	var got []byte
	select {
	case got = <-ctrl.binOut:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for binary frame")
	}
	peer, chunk, err := DecodeBinaryRelay(got)
	if err != nil {
		t.Fatalf("decode forwarded frame: %v", err)
	}
	if peer != testHostID {
		t.Fatalf("forwarded header carries %q, want sender id %q", peer, testHostID)
	}
	if string(chunk) != string(payload) {
		t.Fatal("payload must be forwarded verbatim")
	}
	if met.Snapshot().Messages.RelayedTotal != 1 {
		t.Fatalf("relayed counter = %d", met.Snapshot().Messages.RelayedTotal)
	}

	_ = host.Close()
	_ = ctrl.Close()
}

// TestHubChanRelayFlagsSurvive: a chan-flagged binary frame (ADR-010
// amendment 3) must reach the receiver with flags=1 and the [tag][bytes]
// payload untouched — the receiver demultiplexes tunnel data from media
// on that flag.
func TestHubChanRelayFlagsSurvive(t *testing.T) {
	hub, _ := newTestHub(t)

	host := newFakeConn()
	host.queueEnvelope(helloEnv(RoleHost, testHostID))
	ctrl := newFakeConn()
	ctrl.queueEnvelope(helloEnv(RoleController, testCtrlID))
	go hub.HandleConn(context.Background(), host)
	go hub.HandleConn(context.Background(), ctrl)

	recvEnvelope(t, host) // welcome
	recvEnvelope(t, ctrl)
	waitFor(t, func() bool {
		return hub.lookup(testHostID) != nil && hub.lookup(testCtrlID) != nil
	})

	inner := append([]byte{ChanFiles[0]}, []byte("tunnel-chunk-bytes")...)
	frame, err := EncodeChanRelay(testCtrlID, ChanFiles, inner[1:])
	if err != nil {
		t.Fatal(err)
	}
	host.feed <- &Message{Binary: true, Data: frame}

	var got []byte
	select {
	case got = <-ctrl.binOut:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for binary frame")
	}
	if len(got) < BinaryRelayHeader+1 || got[0] != BinaryRelayVersion {
		t.Fatalf("malformed forwarded frame len=%d", len(got))
	}
	if got[1] != ChanFlag {
		t.Fatalf("forwarded flags = %d, want %d — the tunnel marker died in transit", got[1], ChanFlag)
	}
	peer, chunk, err := DecodeBinaryRelay(got)
	if err != nil {
		t.Fatal(err)
	}
	if peer != testHostID {
		t.Fatalf("forwarded header carries %q, want %q", peer, testHostID)
	}
	if string(chunk) != string(inner) {
		t.Fatal("chan payload must be forwarded verbatim")
	}

	_ = host.Close()
	_ = ctrl.Close()
}

func TestHubBinaryRelayToV1Controller(t *testing.T) {
	hub, _ := newTestHub(t)

	host := newFakeConn()
	host.queueEnvelope(helloEnv(RoleHost, testHostID)) // v2 sender
	ctrl := newFakeConn()
	ctrl.queueEnvelope(helloV1(RoleController, testCtrlID))
	go hub.HandleConn(context.Background(), host)
	go hub.HandleConn(context.Background(), ctrl)

	recvEnvelope(t, host)
	recvEnvelope(t, ctrl)
	waitFor(t, func() bool {
		return hub.lookup(testHostID) != nil && hub.lookup(testCtrlID) != nil
	})

	payload := []byte("chunk-for-an-old-peer")
	frame, _ := EncodeBinaryRelay(testCtrlID, payload)
	host.feed <- &Message{Binary: true, Data: frame}

	// The v1 controller must get exactly the envelope shape it always
	// knew: type relay, from set, base64 data payload.
	got := recvEnvelope(t, ctrl)
	if got.Type != TypeRelay || got.From != testHostID {
		t.Fatalf("bad bridged envelope: %+v", got)
	}
	var rp RelayPayload
	if err := DecodePayload(got, &rp); err != nil {
		t.Fatalf("decode bridged payload: %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(rp.Data)
	if err != nil || string(raw) != string(payload) {
		t.Fatalf("bridged payload mismatch (err %v)", err)
	}

	_ = host.Close()
	_ = ctrl.Close()
}

func TestHubBinaryFromV1SenderRejected(t *testing.T) {
	hub, met := newTestHub(t)

	host := newFakeConn()
	host.queueEnvelope(helloV1(RoleHost, testHostID))
	ctrl := newFakeConn()
	ctrl.queueEnvelope(helloEnv(RoleController, testCtrlID))
	go hub.HandleConn(context.Background(), host)
	go hub.HandleConn(context.Background(), ctrl)

	recvEnvelope(t, host)
	recvEnvelope(t, ctrl)
	waitFor(t, func() bool {
		return hub.lookup(testHostID) != nil && hub.lookup(testCtrlID) != nil
	})

	frame, _ := EncodeBinaryRelay(testCtrlID, []byte("junk"))
	host.feed <- &Message{Binary: true, Data: frame}

	got := recvEnvelope(t, host)
	var ep ErrorPayload
	if err := DecodePayload(got, &ep); err != nil || ep.Code != CodeBadPayload {
		t.Fatalf("expected bad-payload, got %+v (err %v)", ep, err)
	}
	if met.Snapshot().Messages.RelayErrorsTotal != 1 {
		t.Fatal("relay error must be counted")
	}

	_ = host.Close()
	_ = ctrl.Close()
}

func TestHubBinaryMalformed(t *testing.T) {
	hub, met := newTestHub(t)
	host := newFakeConn()
	host.queueEnvelope(helloEnv(RoleHost, testHostID))
	go hub.HandleConn(context.Background(), host)
	recvEnvelope(t, host)
	waitFor(t, func() bool { return hub.lookup(testHostID) != nil })

	// Short frame and wrong frame version both bounce with an error.
	host.feed <- &Message{Binary: true, Data: []byte{1, 2, 3}}
	got := recvEnvelope(t, host)
	var ep ErrorPayload
	if err := DecodePayload(got, &ep); err != nil || ep.Code != CodeBadPayload {
		t.Fatalf("short frame: expected bad-payload, got %+v (err %v)", ep, err)
	}
	frame, _ := EncodeBinaryRelay(testCtrlID, []byte("x"))
	frame[0] = 99
	host.feed <- &Message{Binary: true, Data: frame}
	got = recvEnvelope(t, host)
	if err := DecodePayload(got, &ep); err != nil || ep.Code != CodeBadPayload {
		t.Fatalf("bad version: expected bad-payload, got %+v (err %v)", ep, err)
	}
	if met.Snapshot().Messages.RelayErrorsTotal != 2 {
		t.Fatalf("relay errors = %d, want 2", met.Snapshot().Messages.RelayErrorsTotal)
	}

	_ = host.Close()
}

func TestHubPeerOffline(t *testing.T) {
	hub, met := newTestHub(t)
	host := newFakeConn()
	host.queueEnvelope(helloEnv(RoleHost, testHostID))
	go hub.HandleConn(context.Background(), host)
	recvEnvelope(t, host)
	waitFor(t, func() bool { return hub.lookup(testHostID) != nil })

	host.feed <- &Message{Env: &Envelope{V: ProtoVersion, Type: TypeICE, To: testPeerID}}
	got := recvEnvelope(t, host)
	if got.Type != TypeError {
		t.Fatalf("expected error, got %q", got.Type)
	}
	var ep ErrorPayload
	if err := DecodePayload(got, &ep); err != nil || ep.Code != CodePeerOffline {
		t.Fatalf("expected peer-offline, got %+v (err %v)", ep, err)
	}
	if ep.To != testPeerID {
		t.Fatalf("error payload must mirror the rejected To, got %q", ep.To)
	}
	if met.Snapshot().Messages.RelayErrorsTotal != 1 {
		t.Fatal("relay error must be counted")
	}

	_ = host.Close()
}

func TestHubUnknownTypeRejected(t *testing.T) {
	hub, _ := newTestHub(t)
	host := newFakeConn()
	host.queueEnvelope(helloEnv(RoleHost, testHostID))
	go hub.HandleConn(context.Background(), host)
	recvEnvelope(t, host)
	waitFor(t, func() bool { return hub.lookup(testHostID) != nil })

	host.feed <- &Message{Env: &Envelope{V: ProtoVersion, Type: "bogus"}}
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
	host.queueEnvelope(helloEnv(RoleHost, testHostID))
	go hub.HandleConn(context.Background(), host)
	recvEnvelope(t, host)
	waitFor(t, func() bool { return hub.lookup(testHostID) != nil })

	host.feed <- &Message{Env: helloEnv(RoleHost, testHostID)}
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
	fc.queueEnvelope(&Envelope{
		V:       99,
		Type:    TypeHello,
		Payload: MustPayload(HelloPayload{Role: RoleHost, DeviceID: testHostID, Proto: ProtoVersion}),
	})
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
	a.queueEnvelope(helloEnv(RoleHost, testHostID))
	b := newFakeConn()
	b.queueEnvelope(helloEnv(RoleHost, testHostID))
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

// runHostHandshake drives one host hello against a hub with the given
// registry and returns the connection and the decoded welcome payload.
func runHostHandshake(t *testing.T, reg *fakeRegistry, key ed25519.PrivateKey, id string) (*fakeConn, *WelcomePayload) {
	t.Helper()
	hub, _ := newTestHub(t)
	hub.store = reg
	fc := newFakeConn()
	fc.queueEnvelope(helloEnv(RoleHost, id))
	go hub.HandleConn(context.Background(), fc)
	w := recvEnvelope(t, fc)
	if w.Type != TypeWelcome {
		t.Fatalf("expected welcome, got %q", w.Type)
	}
	var wp WelcomePayload
	if err := DecodePayload(w, &wp); err != nil {
		t.Fatal(err)
	}
	return fc, &wp
}

func TestHubTOFURegistersDeviceKey(t *testing.T) {
	reg := newFakeRegistry()
	fc, wp := runHostHandshake(t, reg, hostKey, testHostID)
	if wp.Challenge != "" {
		t.Fatal("first use must not be challenged (TOFU)")
	}
	if got := reg.keys[testHostID]; len(got) != ed25519.PublicKeySize {
		t.Fatalf("pubkey not registered: %d bytes", len(got))
	}
	waitFor(t, func() bool { return reg.hasUpsert(testHostID) })
	_ = fc.Close()
}

// TestHubStoresWoLMAC checks the hello → registry path for the Wake-on-LAN
// MAC: separators are normalized before storage, and an empty MAC stays
// empty (the field is optional).
func TestHubStoresWoLMAC(t *testing.T) {
	reg := newFakeRegistry()
	hub, _ := newTestHub(t)
	hub.store = reg
	fc := newFakeConn()
	hp := HelloPayload{
		Role:     RoleHost,
		DeviceID: testHostID,
		Name:     "wol-pc",
		Platform: "test",
		PubKey:   pubB64(hostKey),
		Proto:    ProtoVersion,
		WoLMAC:   "AA-BB-CC-DD-EE-FF",
	}
	fc.queueEnvelope(&Envelope{V: ProtoVersion, Type: TypeHello, Payload: MustPayload(hp)})
	go hub.HandleConn(context.Background(), fc)
	w := recvEnvelope(t, fc)
	if w.Type != TypeWelcome {
		t.Fatalf("expected welcome, got %q", w.Type)
	}
	waitFor(t, func() bool { return reg.hasUpsert(testHostID) })
	reg.mu.Lock()
	got := reg.wolMACs[testHostID]
	reg.mu.Unlock()
	if got != "aabbccddeeff" {
		t.Fatalf("registry mac %q, want normalized aabbccddeeff", got)
	}
	_ = fc.Close()
}

func TestHubChallengeAuthAccepted(t *testing.T) {
	reg := newFakeRegistry()
	if err := reg.SetDevicePubKey(context.Background(), testHostID, hostKey.Public().(ed25519.PublicKey)); err != nil {
		t.Fatal(err)
	}
	fc, wp := runHostHandshake(t, reg, hostKey, testHostID)
	if wp.Challenge == "" {
		t.Fatal("known key must be challenged")
	}
	if len(wp.Challenge) != 64 {
		t.Fatalf("challenge %q must be 32-byte hex", wp.Challenge)
	}
	// The hub now waits for the auth envelope.
	fc.feed <- &Message{Env: authEnv(testHostID, wp.Challenge, hostKey)}
	waitFor(t, func() bool { return reg.hasUpsert(testHostID) })
	select {
	case e := <-fc.out:
		t.Fatalf("unexpected envelope after valid auth: %+v", e)
	default:
	}
	_ = fc.Close()
}

func TestHubBadSignatureRejected(t *testing.T) {
	reg := newFakeRegistry()
	_ = reg.SetDevicePubKey(context.Background(), testHostID, hostKey.Public().(ed25519.PublicKey))
	fc, wp := runHostHandshake(t, reg, hostKey, testHostID)
	// Sign with the WRONG key (peer's).
	fc.feed <- &Message{Env: authEnv(testHostID, wp.Challenge, peerKey)}
	e := recvEnvelope(t, fc)
	if e.Type != TypeError {
		t.Fatalf("expected error, got %q", e.Type)
	}
	var ep ErrorPayload
	if err := DecodePayload(e, &ep); err != nil || ep.Code != CodeBadAuth {
		t.Fatalf("expected bad-auth, got %+v", ep)
	}
	waitFor(t, func() bool {
		select {
		case <-fc.closed:
			return true
		default:
			return false
		}
	})
	if reg.hasUpsert(testHostID) {
		t.Fatal("rejected session must not be registered")
	}
}

func TestHubKeyMismatchRejected(t *testing.T) {
	reg := newFakeRegistry()
	// The id is registered under the peer's key; the host presents its own.
	_ = reg.SetDevicePubKey(context.Background(), testHostID, peerKey.Public().(ed25519.PublicKey))
	hub, _ := newTestHub(t)
	hub.store = reg
	fc := newFakeConn()
	fc.queueEnvelope(helloEnv(RoleHost, testHostID))
	go hub.HandleConn(context.Background(), fc)
	e := recvEnvelope(t, fc)
	if e.Type != TypeError {
		t.Fatalf("expected error, got %q", e.Type)
	}
	var ep ErrorPayload
	if err := DecodePayload(e, &ep); err != nil || ep.Code != CodeBadAuth {
		t.Fatalf("expected bad-auth on key mismatch, got %+v", ep)
	}
	waitFor(t, func() bool {
		select {
		case <-fc.closed:
			return true
		default:
			return false
		}
	})
}

func TestHubControllerWithPubkeyRejected(t *testing.T) {
	hub, _ := newTestHub(t)
	fc := newFakeConn()
	env := helloEnv(RoleController, testCtrlID)
	var hp HelloPayload
	if err := DecodePayload(env, &hp); err != nil {
		t.Fatal(err)
	}
	hp.PubKey = pubB64(hostKey)
	fc.queueEnvelope(&Envelope{V: ProtoVersion, Type: TypeHello, Payload: MustPayload(hp)})
	go hub.HandleConn(context.Background(), fc)
	e := recvEnvelope(t, fc)
	if e.Type != TypeError {
		t.Fatalf("expected error, got %q", e.Type)
	}
	var ep ErrorPayload
	if err := DecodePayload(e, &ep); err != nil || ep.Code != CodeBadPayload {
		t.Fatalf("expected bad-payload, got %+v", ep)
	}
}

// TestValidateHelloWoLMAC covers the optional Wake-on-LAN MAC field.
func TestValidateHelloWoLMAC(t *testing.T) {
	base := HelloPayload{
		Role:     RoleHost,
		DeviceID: testHostID,
		PubKey:   pubB64(hostKey),
		Proto:    ProtoVersion,
	}
	cases := []struct {
		name   string
		mac    string
		role   string
		wantOK bool
	}{
		{"host with mac", "aabbccddeeff", RoleHost, true},
		{"host with separators", "AA:BB:CC:DD:EE:FF", RoleHost, true},
		{"host without mac", "", RoleHost, true},
		{"host bad hex", "zzbbccddeeff", RoleHost, false},
		{"host short", "aabbcc", RoleHost, false},
		{"controller with mac", "aabbccddeeff", RoleController, false},
	}
	for _, c := range cases {
		hp := base
		hp.WoLMAC = c.mac
		hp.Role = c.role
		if c.role == RoleController {
			hp.PubKey = "" // controllers never send one
		}
		err := ValidateHello(&hp)
		if c.wantOK && err != nil {
			t.Fatalf("%s: unexpected error %v", c.name, err)
		}
		if !c.wantOK && err == nil {
			t.Fatalf("%s: accepted, want rejection", c.name)
		}
	}
}

func reportEnv(device, controller string, mutate func(*SessionReportPayload)) *Envelope {
	rp := SessionReportPayload{
		Kind:       ReportKind,
		Device:     device,
		Controller: controller,
		Transport:  TransportRelay,
		StartedAt:  1000,
		EndedAt:    1065,
		DurationMS: 65000,
		BytesTX:    4096,
	}
	if mutate != nil {
		mutate(&rp)
	}
	return &Envelope{V: ProtoVersion, Type: TypeReport, Payload: MustPayload(rp)}
}

// TestHubAcceptsSessionReport drives a registered host through the
// handshake, then sends a report and expects the sink to receive the
// clamped, parsed record.
func TestHubAcceptsSessionReport(t *testing.T) {
	reg := newFakeRegistry()
	hub, _ := newTestHub(t)
	hub.store = reg
	var got SessionReportPayload
	done := make(chan struct{})
	hub.SetReportSink(func(rp SessionReportPayload) {
		got = rp
		close(done)
	})
	fc := newFakeConn()
	fc.queueEnvelope(helloEnv(RoleHost, testHostID))
	go hub.HandleConn(context.Background(), fc)
	_ = recvEnvelope(t, fc) // welcome

	fc.feed <- &Message{Env: reportEnv(testHostID, testPeerID, nil)}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("sink never called")
	}
	if got.Device != testHostID || got.Controller != testPeerID ||
		got.Transport != TransportRelay || got.BytesTX != 4096 || got.DurationMS != 65000 {
		t.Fatalf("report mismatch: %+v", got)
	}
	_ = fc.Close()
}

// TestHubRejectsSessionReport covers the identity and sanity gates: a
// controller cannot report, a host cannot vouch for another device, and
// garbage payloads never reach the sink.
func TestHubRejectsSessionReport(t *testing.T) {
	send := func(t *testing.T, role, id string, env *Envelope) *ErrorPayload {
		t.Helper()
		hub, _ := newTestHub(t)
		// A fresh registry per call: every hello goes through the TOFU
		// first-use path (no challenge), so the report lands on a hub
		// that is ready for it.
		hub.store = newFakeRegistry()
		calls := 0
		hub.SetReportSink(func(SessionReportPayload) { calls++ })
		fc := newFakeConn()
		fc.queueEnvelope(helloEnv(role, id))
		go hub.HandleConn(context.Background(), fc)
		_ = recvEnvelope(t, fc) // welcome
		fc.feed <- &Message{Env: env}
		e := recvEnvelope(t, fc)
		if e.Type != TypeError {
			t.Fatalf("%s: expected error, got %q", env.Payload, e.Type)
		}
		var ep ErrorPayload
		if err := DecodePayload(e, &ep); err != nil || ep.Code != CodeBadPayload {
			t.Fatalf("expected bad-payload, got %+v (%v)", ep, err)
		}
		if calls != 0 {
			t.Fatal("rejected report must not reach the sink")
		}
		_ = fc.Close()
		return &ep
	}

	// Controller: not your business.
	send(t, RoleController, testPeerID, reportEnv(testPeerID, testHostID, nil))
	// Host vouching for a different device: spoof, rejected.
	send(t, RoleHost, testHostID, reportEnv(testPeerID, testPeerID, nil))
	// Controller id not a device id.
	send(t, RoleHost, testHostID, reportEnv(testHostID, "not-a-device-id", nil))
	// Inverted timestamps.
	send(t, RoleHost, testHostID, reportEnv(testHostID, testPeerID, func(rp *SessionReportPayload) {
		rp.EndedAt = 500
	}))
	// Wrong kind marker.
	send(t, RoleHost, testHostID, reportEnv(testHostID, testPeerID, func(rp *SessionReportPayload) {
		rp.Kind = "other"
	}))
}

// TestHubClampsSessionReport: negative counters are floored, oversized
// durations capped.
func TestHubClampsSessionReport(t *testing.T) {
	hub, _ := newTestHub(t)
	var got SessionReportPayload
	done := make(chan struct{})
	hub.SetReportSink(func(rp SessionReportPayload) {
		got = rp
		close(done)
	})
	reg := newFakeRegistry()
	hub.store = reg
	fc := newFakeConn()
	fc.queueEnvelope(helloEnv(RoleHost, testHostID))
	go hub.HandleConn(context.Background(), fc)
	_ = recvEnvelope(t, fc) // welcome

	rp := SessionReportPayload{
		Kind: ReportKind, Device: testHostID, Controller: testPeerID,
		StartedAt: 1000, EndedAt: 1065,
		DurationMS: 1 << 40, BytesTX: -99, InputEvents: -5,
	}
	fc.feed <- &Message{Env: &Envelope{V: ProtoVersion, Type: TypeReport, Payload: MustPayload(rp)}}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("sink never called")
	}
	if got.DurationMS != 7*24*3600*1000 || got.BytesTX != -1 || got.InputEvents != 0 {
		t.Fatalf("clamping wrong: %+v", got)
	}
	_ = fc.Close()
}

// TestHubControllerTokenGate (ADR-012): with a verifier installed,
// controller hellos need a valid token — tokenless ones are rejected
// with CodeBadAuth before registration; hosts are unaffected. Without a
// verifier (nil) everything passes (unit/test hubs).
func TestHubControllerTokenGate(t *testing.T) {
	hub, _ := newTestHub(t)
	accepted := map[string]bool{"good": true}
	hub.SetControllerTokenVerifier(func(tok string) bool { return accepted[tok] })

	// Controller without a token: rejected with bad-auth, no welcome.
	fc := newFakeConn()
	fc.queueEnvelope(helloEnv(RoleController, testPeerID))
	done := make(chan struct{})
	go func() {
		hub.HandleConn(context.Background(), fc)
		close(done)
	}()
	e := recvEnvelope(t, fc)
	if e.Type != TypeError || e.Payload == nil {
		t.Fatalf("want error envelope, got %q", e.Type)
	}
	var ep ErrorPayload
	if err := DecodePayload(e, &ep); err != nil || ep.Code != CodeBadAuth {
		t.Fatalf("error payload %+v (err %v)", ep, err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("connection not closed after rejection")
	}

	// Controller with a valid token: welcome.
	fc2 := newFakeConn()
	hp := HelloPayload{Role: RoleController, DeviceID: testPeerID, Name: "web", Proto: ProtoVersion, Token: "good"}
	fc2.queueEnvelope(&Envelope{V: ProtoVersion, Type: TypeHello, Payload: MustPayload(hp)})
	go hub.HandleConn(context.Background(), fc2)
	if w := recvEnvelope(t, fc2); w.Type != TypeWelcome {
		t.Fatalf("tokened controller must get welcome, got %q", w.Type)
	}
	_ = fc2.Close()

	// Host hellos carry no token and stay welcome (device keys gate them).
	fc3 := newFakeConn()
	fc3.queueEnvelope(helloEnv(RoleHost, testHostID))
	go hub.HandleConn(context.Background(), fc3)
	if w := recvEnvelope(t, fc3); w.Type != TypeWelcome {
		t.Fatalf("host must get welcome, got %q", w.Type)
	}
	_ = fc3.Close()

	// No verifier at all: tokenless controller still connects (older
	// deployments / unit hubs).
	hub2, _ := newTestHub(t)
	fc4 := newFakeConn()
	fc4.queueEnvelope(helloEnv(RoleController, testPeerID))
	go hub2.HandleConn(context.Background(), fc4)
	if w := recvEnvelope(t, fc4); w.Type != TypeWelcome {
		t.Fatalf("verifier-less hub must welcome controllers, got %q", w.Type)
	}
	_ = fc4.Close()
}
