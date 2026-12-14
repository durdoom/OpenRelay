package signaling_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"

	"openrelay/internal/metrics"
	"openrelay/internal/signaling"
)

func TestWSSignalingEndToEnd(t *testing.T) {
	hub := signaling.NewHub(nil, metrics.New(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	r := chi.NewRouter()
	r.Get("/ws", func(w http.ResponseWriter, req *http.Request) {
		c, err := signaling.Upgrade(w, req)
		if err != nil {
			return
		}
		hub.HandleConn(req.Context(), c)
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"

	dial := func(t *testing.T) *websocket.Conn {
		t.Helper()
		c, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		return c
	}
	mustWrite := func(t *testing.T, c *websocket.Conn, e *signaling.Envelope) {
		t.Helper()
		if err := c.WriteJSON(e); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	mustRead := func(t *testing.T, c *websocket.Conn) *signaling.Envelope {
		t.Helper()
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		var e signaling.Envelope
		if err := c.ReadJSON(&e); err != nil {
			t.Fatalf("read: %v", err)
		}
		return &e
	}

	// Version negotiation: a wrong envelope version must be rejected.
	bad := dial(t)
	t.Cleanup(func() { _ = bad.Close() })
	mustWrite(t, bad, &signaling.Envelope{
		V:       42,
		Type:    signaling.TypeHello,
		Payload: mustRaw(t, signaling.HelloPayload{Role: signaling.RoleHost, DeviceID: testID("d"), Proto: 1}),
	})
	got := mustRead(t, bad)
	if got.Type != signaling.TypeError {
		t.Fatalf("expected error, got %q", got.Type)
	}
	var ep signaling.ErrorPayload
	if err := signaling.DecodePayload(got, &ep); err != nil || ep.Code != signaling.CodeUnsupportedVersion {
		t.Fatalf("expected unsupported-version, got %+v (err %v)", ep, err)
	}

	host := dial(t)
	t.Cleanup(func() { _ = host.Close() })
	ctrl := dial(t)
	t.Cleanup(func() { _ = ctrl.Close() })

	// Host hello requires a key-bound device id (ADR-005).
	hostKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
	hostSum := sha256.Sum256(hostKey.Public().(ed25519.PublicKey))
	hostID, ctrlID := hex.EncodeToString(hostSum[:16]), testID("b")

	mustWrite(t, host, &signaling.Envelope{
		V:    signaling.ProtoVersion,
		Type: signaling.TypeHello,
		Payload: mustRaw(t, signaling.HelloPayload{
			Role:     signaling.RoleHost,
			DeviceID: hostID,
			Name:     "host-test",
			Platform: "linux",
			PubKey:   base64.StdEncoding.EncodeToString(hostKey.Public().(ed25519.PublicKey)),
			Proto:    signaling.ProtoVersion,
		}),
	})
	w := mustRead(t, host)
	if w.Type != signaling.TypeWelcome {
		t.Fatalf("expected welcome, got %q", w.Type)
	}
	var wp signaling.WelcomePayload
	if err := signaling.DecodePayload(w, &wp); err != nil {
		t.Fatalf("decode welcome: %v", err)
	}
	if wp.DeviceID != hostID || wp.Proto != signaling.ProtoVersion {
		t.Fatalf("bad welcome payload: %+v", wp)
	}

	mustWrite(t, ctrl, &signaling.Envelope{
		V:       signaling.ProtoVersion,
		Type:    signaling.TypeHello,
		Payload: mustRaw(t, signaling.HelloPayload{Role: signaling.RoleController, DeviceID: ctrlID, Name: "ctrl-test", Proto: signaling.ProtoVersion}),
	})
	if w := mustRead(t, ctrl); w.Type != signaling.TypeWelcome {
		t.Fatalf("expected welcome, got %q", w.Type)
	}

	// offer relay: host → controller, with from and payload preserved
	mustWrite(t, host, &signaling.Envelope{
		V:       signaling.ProtoVersion,
		Type:    signaling.TypeOffer,
		To:      ctrlID,
		Payload: mustRaw(t, map[string]string{"sdp": "fake-offline-sdp"}),
	})
	relayed := mustRead(t, ctrl)
	if relayed.Type != signaling.TypeOffer || relayed.From != hostID {
		t.Fatalf("bad relayed envelope: %+v", relayed)
	}
	var sdp map[string]string
	if err := signaling.DecodePayload(relayed, &sdp); err != nil || sdp["sdp"] != "fake-offline-sdp" {
		t.Fatalf("payload must survive the relay verbatim: %v (%v)", sdp, err)
	}

	// offline peer → structured error back to the sender
	mustWrite(t, host, &signaling.Envelope{
		V:       signaling.ProtoVersion,
		Type:    signaling.TypeICE,
		To:      testID("c"),
		Payload: mustRaw(t, map[string]string{"candidate": "x"}),
	})
	errEnv := mustRead(t, host)
	if errEnv.Type != signaling.TypeError {
		t.Fatalf("expected error, got %q", errEnv.Type)
	}
	if err := signaling.DecodePayload(errEnv, &ep); err != nil || ep.Code != signaling.CodePeerOffline {
		t.Fatalf("expected peer-offline, got %+v (err %v)", ep, err)
	}
	if ep.To != testID("c") {
		t.Fatalf("peer-offline must mirror the rejected To, got %q", ep.To)
	}

	// unknown type → structured error
	mustWrite(t, host, &signaling.Envelope{V: signaling.ProtoVersion, Type: "nonsense"})
	errEnv = mustRead(t, host)
	if err := signaling.DecodePayload(errEnv, &ep); err != nil || ep.Code != signaling.CodeUnknownType {
		t.Fatalf("expected unknown-type, got %+v (err %v)", ep, err)
	}
}

func testID(prefix string) string {
	out := ""
	for len(out) < 32 {
		out += prefix
	}
	return out[:32]
}

// TestWSBinaryRelayEndToEnd pushes a binary relay frame through a real
// WebSocket pair (protocol 2, ADR-010): the hub rewrites the header to
// the sender's id and forwards the payload verbatim; a protocol-1
// controller receives the same payload wrapped in the classic base64
// JSON envelope instead.
func TestWSBinaryRelayEndToEnd(t *testing.T) {
	hub := signaling.NewHub(nil, metrics.New(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	r := chi.NewRouter()
	r.Get("/ws", func(w http.ResponseWriter, req *http.Request) {
		c, err := signaling.Upgrade(w, req)
		if err != nil {
			return
		}
		hub.HandleConn(req.Context(), c)
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"

	hostKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{8}, 32))
	hostSum := sha256.Sum256(hostKey.Public().(ed25519.PublicKey))
	hostID := hex.EncodeToString(hostSum[:16])
	ctrlID := testID("e")

	connect := func(t *testing.T, role, id string, proto int) *websocket.Conn {
		t.Helper()
		c, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		hp := signaling.HelloPayload{
			Role:     role,
			DeviceID: id,
			Name:     id[:8],
			Proto:    proto,
		}
		if role == signaling.RoleHost {
			hp.PubKey = base64.StdEncoding.EncodeToString(hostKey.Public().(ed25519.PublicKey))
		}
		hello := signaling.Envelope{
			V:       proto,
			Type:    signaling.TypeHello,
			Payload: mustRaw(t, hp),
		}
		if err := c.WriteJSON(&hello); err != nil {
			t.Fatalf("hello: %v", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		var w signaling.Envelope
		if err := c.ReadJSON(&w); err != nil || w.Type != signaling.TypeWelcome {
			t.Fatalf("expected welcome, got %+v (err %v)", w, err)
		}
		var wp signaling.WelcomePayload
		if err := signaling.DecodePayload(&w, &wp); err != nil || wp.Proto != proto {
			t.Fatalf("welcome must echo the negotiated proto %d: %+v (err %v)", proto, wp, err)
		}
		return c
	}

	payload := []byte("e2e-binary-chunk\xff\x00payload")

	// v2 host → v2 controller: raw binary frame, header rewritten.
	host := connect(t, signaling.RoleHost, hostID, signaling.ProtoVersion)
	ctrl := connect(t, signaling.RoleController, ctrlID, signaling.ProtoVersion)
	frame, err := signaling.EncodeBinaryRelay(ctrlID, payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.WriteMessage(websocket.BinaryMessage, frame); err != nil {
		t.Fatalf("write binary: %v", err)
	}
	_ = ctrl.SetReadDeadline(time.Now().Add(3 * time.Second))
	mt, data, err := ctrl.ReadMessage()
	if err != nil {
		t.Fatalf("read binary: %v", err)
	}
	if mt != websocket.BinaryMessage {
		t.Fatalf("expected binary frame, got message type %d", mt)
	}
	peer, chunk, err := signaling.DecodeBinaryRelay(data)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if peer != hostID || string(chunk) != string(payload) {
		t.Fatalf("forwarded frame: peer=%q payload=%q", peer, chunk)
	}

	// v2 host → v1 controller: base64 JSON envelope bridge.
	oldCtrl := connect(t, signaling.RoleController, testID("f"), 1)
	frame2, _ := signaling.EncodeBinaryRelay(testID("f"), payload)
	if err := host.WriteMessage(websocket.BinaryMessage, frame2); err != nil {
		t.Fatalf("write binary to v1: %v", err)
	}
	_ = oldCtrl.SetReadDeadline(time.Now().Add(3 * time.Second))
	var env signaling.Envelope
	if err := oldCtrl.ReadJSON(&env); err != nil || env.Type != signaling.TypeRelay || env.From != hostID {
		t.Fatalf("expected relay envelope, got %+v (err %v)", env, err)
	}
	var rp signaling.RelayPayload
	if err := signaling.DecodePayload(&env, &rp); err != nil {
		t.Fatalf("decode bridged payload: %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(rp.Data)
	if err != nil || string(raw) != string(payload) {
		t.Fatalf("bridged payload mismatch: %q (err %v)", raw, err)
	}
}

func mustRaw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}
