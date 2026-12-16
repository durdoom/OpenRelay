package signaling

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"openrelay/internal/metrics"
	"openrelay/internal/version"
	"openrelay/internal/wol"
)

// AuthTimeout bounds how long the server waits for the auth envelope from a
// challenged host. A variable so tests can shorten it.
var AuthTimeout = 10 * time.Second

// Preview RPC errors (device-list thumbnails).
var (
	ErrHostOffline     = errors.New("device is offline")
	ErrPreviewBusy     = errors.New("preview already in flight")
	ErrPreviewTimedOut = errors.New("preview timed out")
)

// DeviceStore persists the device registry; the hub updates it when hosts
// register. Implementations must tolerate concurrent calls.
type DeviceStore interface {
	UpsertHost(ctx context.Context, id, name, platform, mode, wolMAC string) error
}

// HostRegistry is the device-facing store the hub needs (ADR-005): host
// rows plus public-key bookkeeping for TOFU device authentication.
type HostRegistry interface {
	DeviceStore
	DevicePubKey(ctx context.Context, id string) ([]byte, error)
	SetDevicePubKey(ctx context.Context, id string, pub []byte) error
}

// session is one registered connection.
type session struct {
	id       string
	role     string
	name     string
	platform string
	mode     string
	wolMAC   string
	// logins is the host's login-session snapshot from hello (session
	// targeting): who is logged on where. Live-only state — it rides on
	// the connection and resets to whatever the next hello says, so a
	// stale RDP session never outlives the agent that advertised it.
	logins []LoginSession
	conn   Conn
	// proto is the newest protocol version this peer announced (hello
	// payload); helloV the envelope version it greeted with. They gate
	// binary relay frames (protocol 2): a v2 peer receives raw binary
	// frames, a v1 peer gets the payload wrapped in JSON envelopes —
	// the hub bridges, so senders never need the peer's version.
	proto  int
	helloV int
}

// idHex returns the session id's raw 16 bytes for binary relay headers.
func (s *session) idHex() []byte {
	b, _ := hex.DecodeString(s.id)
	return b
}

// Hub routes envelopes between registered sessions (ADR-001).
type Hub struct {
	mu          sync.RWMutex
	hosts       map[string]*session
	controllers map[string]*session
	// sessions is the current view session per host id (the admin
	// panel's "active session" row): controller, transport, start time
	// and the relayed byte count. Inferred from routing taps — offer
	// starts it, bye / ctrl session-ended / disconnect clears it — so
	// both transports look the same here.
	sessions map[string]*deviceSession

	store HostRegistry
	met   *metrics.Metrics
	log   *slog.Logger
	// reports, when set, receives one parsed session report per finished
	// agent-side session (session audit). Best-effort: errors only log.
	reports func(SessionReportPayload)
	// tokenVer, when set, gates controller hellos (ADR-012): the hello
	// must carry a valid controller access token minted by the admin
	// plane. Hosts authenticate via device keys and skip this.
	tokenVer func(string) bool
	// previews holds one pending thumbnail request per host id
	// (device-list previews): the channel carries the agent's answer.
	// A non-empty entry means a request is in flight — concurrent
	// requests for the same host are refused instead of stacking
	// captures on the agent.
	previews map[string]*pendingPreview
}

// pendingPreview is one in-flight thumbnail request: the reply
// channel plus the owning host id (disconnect cleanup).
type pendingPreview struct {
	host string
	ch   chan previewResult
}

// previewResult is one answered (or timed out / failed) thumbnail
// request.
type previewResult struct {
	jpeg []byte
	err  error
}

// deviceSession is the hub's view of one active view session on a host.
type deviceSession struct {
	controller string
	transport  string // "relay" or "p2p"
	started    time.Time
	bytes      int64
}

// SessionInfo is the exported snapshot for the admin plane.
type SessionInfo struct {
	Controller string    `json:"controller"`
	Transport  string    `json:"transport"`
	Started    time.Time `json:"started"`
	Bytes      int64     `json:"bytes"`
}

// NewHub builds a hub. store and met may be nil (tests). A nil store
// disables device authentication (unit tests only; production always
// passes the SQLite store).
func NewHub(store HostRegistry, met *metrics.Metrics, log *slog.Logger) *Hub {
	if log == nil {
		log = slog.Default()
	}
	return &Hub{
		hosts:       make(map[string]*session),
		controllers: make(map[string]*session),
		sessions:    make(map[string]*deviceSession),
		previews:    make(map[string]*pendingPreview),
		store:       store,
		met:         met,
		log:         log,
	}
}

// SetReportSink installs the session-audit sink (the store). Call once
// before HandleConn traffic; the sink must tolerate concurrent calls.
func (h *Hub) SetReportSink(fn func(SessionReportPayload)) {
	h.reports = fn
}

// SetControllerTokenVerifier installs the controller access gate
// (ADR-012): controller hellos must carry a token the verifier accepts.
// nil (tests, unit hubs) disables the gate.
func (h *Hub) SetControllerTokenVerifier(fn func(string) bool) {
	h.tokenVer = fn
}

// HandleConn runs the full lifecycle of one connection: hello handshake
// (including device-key authentication, ADR-005), registration, relay loop.
// It always closes conn before returning.
func (h *Hub) HandleConn(ctx context.Context, conn Conn) {
	defer func() { _ = conn.Close() }()

	s, err := h.handshake(ctx, conn)
	if err != nil {
		h.log.Debug("handshake failed", "err", err)
		return
	}
	h.register(s)
	defer h.unregister(s)

	if s.role == RoleHost && h.store != nil {
		go h.storeDevice(s.id, s.name, s.platform, s.mode, s.wolMAC)
	}

	h.readLoop(ctx, s)
}

func (h *Hub) storeDevice(id, name, platform, mode, wolMAC string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.store.UpsertHost(ctx, id, name, platform, mode, wolMAC); err != nil {
		h.log.Warn("device upsert failed", "device", id, "err", err)
	}
}

// handshake reads hello, authenticates the device (ADR-005: TOFU on first
// use, Ed25519 challenge/response for known keys), writes the welcome, and
// — for challenged hosts — verifies the auth reply. On return the client is
// fully registered on the wire and the server may relay.
func (h *Hub) handshake(ctx context.Context, conn Conn) (*session, error) {
	if ds, ok := conn.(deadlineSetter); ok {
		_ = ds.SetReadDeadline(time.Now().Add(HelloTimeout))
	}
	msg, err := conn.Read()
	if ds, ok := conn.(deadlineSetter); ok {
		_ = ds.SetReadDeadline(time.Time{})
	}
	if err != nil {
		return nil, fmt.Errorf("read hello: %w", err)
	}
	if msg.Binary {
		return nil, errors.New("binary frame during handshake")
	}
	env := msg.Env
	if env.Type != TypeHello {
		h.reject(conn, env, CodeBadPayload, "first message must be hello")
		return nil, errors.New("first message is not hello")
	}
	if env.V < MinProtoVersion || env.V > ProtoVersion {
		h.reject(conn, env, CodeUnsupportedVersion,
			fmt.Sprintf("protocol version %d not supported, want %d..%d", env.V, MinProtoVersion, ProtoVersion))
		return nil, errors.New("unsupported protocol version")
	}
	var hp HelloPayload
	if err := json.Unmarshal(env.Payload, &hp); err != nil {
		h.reject(conn, env, CodeBadPayload, "malformed hello payload")
		return nil, fmt.Errorf("decode hello: %w", err)
	}
	if err := ValidateHello(&hp); err != nil {
		h.reject(conn, env, CodeBadPayload, err.Error())
		return nil, err
	}
	// Controller access (ADR-012): the hello must carry a valid
	// controller token minted by the admin plane. Verified before any
	// registration so a tokenless probe learns nothing beyond the
	// rejection.
	if hp.Role == RoleController && h.tokenVer != nil && !h.tokenVer(hp.Token) {
		h.reject(conn, env, CodeBadAuth, "controller token required (log in with the admin code)")
		return nil, errors.New("controller token rejected")
	}
	if h.met != nil {
		h.met.Hello()
	}

	// Device authentication applies to hosts with a backing registry.
	challenge := ""
	if hp.Role == RoleHost && h.store != nil {
		pub, _ := base64.StdEncoding.DecodeString(hp.PubKey)
		// (nil, nil) means the device is unknown or has no key yet — the
		// TOFU registration path; anything else is a real failure.
		stored, err := h.store.DevicePubKey(ctx, hp.DeviceID)
		switch {
		case err != nil:
			return nil, fmt.Errorf("device lookup: %w", err)
		case len(stored) == 0:
			// First use: trust this hello's key — the id is derived from
			// it, so the claim is self-consistent. The operator learns the
			// device from the audit log at first connect.
			if err := h.store.SetDevicePubKey(ctx, hp.DeviceID, pub); err != nil {
				return nil, fmt.Errorf("register pubkey: %w", err)
			}
			h.log.Info("device key registered (first use)", "device", hp.DeviceID)
		case !bytes.Equal(stored, pub):
			// A different key claims this id: never accept.
			h.log.Warn("device key mismatch", "device", hp.DeviceID)
			h.reject(conn, env, CodeBadAuth, "device id is registered with a different key")
			return nil, errors.New("pubkey mismatch")
		default:
			// Known key: prove possession.
			challenge = challengeHex()
		}
	}

	welcome := &Envelope{
		// Echo the peer's envelope version: strict old clients may
		// check it, and it costs nothing.
		V:    env.V,
		Type: TypeWelcome,
		Payload: MustPayload(WelcomePayload{
			DeviceID: hp.DeviceID,
			// The negotiated version for this connection: the newer of
			// the peer's announcements capped by what the hub speaks.
			// v2 peers use it to switch relay media to binary frames.
			Proto:     hp.Proto,
			Server:    "openrelay/" + version.String(),
			ICE:       []ICEServer{},
			Challenge: challenge,
			Reports:   true,
		}),
	}
	if err := conn.WriteEnvelope(welcome); err != nil {
		return nil, fmt.Errorf("welcome write: %w", err)
	}

	if challenge != "" {
		if err := h.verifyAuth(conn, hp.DeviceID, challenge); err != nil {
			return nil, err
		}
	}

	// Normalize the advertised MAC to canonical 12-hex for storage
	// (ValidateHello already accepted separators).
	wolMAC, _ := wol.NormalizeMAC(hp.WoLMAC)

	return &session{
		id:       hp.DeviceID,
		role:     hp.Role,
		name:     hp.Name,
		platform: hp.Platform,
		mode:     hp.Mode,
		wolMAC:   wolMAC,
		logins:   hp.Sessions,
		conn:     conn,
		proto:    hp.Proto,
		helloV:   env.V,
	}, nil
}

// verifyAuth reads the auth envelope and checks the challenge signature.
func (h *Hub) verifyAuth(conn Conn, deviceID, challenge string) error {
	if ds, ok := conn.(deadlineSetter); ok {
		_ = ds.SetReadDeadline(time.Now().Add(AuthTimeout))
	}
	msg, err := conn.Read()
	if ds, ok := conn.(deadlineSetter); ok {
		_ = ds.SetReadDeadline(time.Time{})
	}
	if err != nil {
		return fmt.Errorf("read auth: %w", err)
	}
	if msg.Binary || msg.Env == nil {
		return errors.New("binary frame during auth")
	}
	env := msg.Env
	if env.Type != TypeAuth {
		h.reject(conn, env, CodeBadAuth, "expected auth")
		return errors.New("expected auth envelope")
	}
	var ap AuthPayload
	if err := json.Unmarshal(env.Payload, &ap); err != nil || ap.Nonce != challenge {
		h.reject(conn, env, CodeBadAuth, "auth nonce mismatch")
		return errors.New("auth nonce mismatch")
	}
	pub, err := h.store.DevicePubKey(context.Background(), deviceID)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("read stored pubkey: %w", err)
	}
	sig, err := base64.StdEncoding.DecodeString(ap.Sig)
	if err != nil || !ed25519.Verify(ed25519.PublicKey(pub), AuthMessage(deviceID, challenge), sig) {
		h.log.Warn("device auth failed", "device", deviceID)
		h.reject(conn, env, CodeBadAuth, "signature verification failed")
		return errors.New("auth signature invalid")
	}
	h.log.Info("device authenticated", "device", deviceID)
	return nil
}

// challengeHex returns 32 random bytes as hex.
func challengeHex() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// register inserts the session, replacing any older session with the same id
// (ADR-001 rule 2: reconnect semantics).
func (h *Hub) register(s *session) {
	h.mu.Lock()
	m := h.registry(s.role)
	if old, ok := m[s.id]; ok && old != s {
		_ = old.conn.Close()
		h.log.Info("session replaced", "role", s.role, "device", s.id)
	}
	m[s.id] = s
	h.mu.Unlock()
	h.countOnline(s.role, 1)
	h.log.Info("session registered", "role", s.role, "device", s.id, "name", s.name)
}

// unregister removes the session if it is still the registered one.
func (h *Hub) unregister(s *session) {
	h.mu.Lock()
	m := h.registry(s.role)
	if cur, ok := m[s.id]; ok && cur == s {
		delete(m, s.id)
	}
	// A disconnect ends the device's session view: hosts own theirs;
	// a controller's session dies with it too (the agent may notice
	// later, but the panel should stop showing the session at once).
	if s.role == RoleHost {
		delete(h.sessions, s.id)
		// Pending thumbnail requests die with the connection.
		for reqID, p := range h.previews {
			if p.host != s.id {
				continue
			}
			delete(h.previews, reqID)
			p.ch <- previewResult{err: ErrHostOffline}
		}
	} else {
		for id, ds := range h.sessions {
			if ds.controller == s.id {
				delete(h.sessions, id)
			}
		}
	}
	h.mu.Unlock()
	h.countOnline(s.role, -1)
	h.log.Info("session closed", "role", s.role, "device", s.id)
}

func (h *Hub) countOnline(role string, delta int64) {
	if h.met == nil {
		return
	}
	if role == RoleHost {
		h.met.HostOnline(delta)
	} else {
		h.met.ControllerOnline(delta)
	}
}

func (h *Hub) registry(role string) map[string]*session {
	if role == RoleHost {
		return h.hosts
	}
	return h.controllers
}

// relayedTypes lists envelope types the hub forwards verbatim (ADR-001).
// TypeRelay carries relay-transport media (ADR-010): opaque chunk/text
// payloads between an authorized controller and a host that accepted a
// relay offer.
var relayedTypes = map[string]bool{
	TypeOffer:  true,
	TypeAnswer: true,
	TypeICE:    true,
	TypeBye:    true,
	TypeCtrl:   true,
	TypeRelay:  true,
}

func (h *Hub) readLoop(ctx context.Context, s *session) {
	for {
		msg, err := s.conn.Read()
		if err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		default:
		}
		if msg.Binary {
			h.routeBinary(s, msg.Data)
			continue
		}
		h.route(s, msg.Env)
	}
}

// routeBinary forwards one binary relay frame (protocol 2, ADR-010):
// raw media bytes through the hub with no JSON or base64 on the path.
// The header carries the destination on the way in and is rewritten to
// the sender's id on the way out; a v1 destination gets the payload
// wrapped in the classic JSON relay envelope instead, so any v2 sender
// can stream to any peer.
func (h *Hub) routeBinary(s *session, frame []byte) {
	if s.proto < 2 {
		// Only negotiated v2 senders may use binary frames at all.
		h.reject(s.conn, &Envelope{To: s.id}, CodeBadPayload,
			"binary relay frames require hello proto 2")
		if h.met != nil {
			h.met.RelayError()
		}
		return
	}
	if len(frame) < BinaryRelayHeader || frame[0] != BinaryRelayVersion {
		if h.met != nil {
			h.met.RelayError()
		}
		h.reject(s.conn, &Envelope{To: s.id}, CodeBadPayload, "malformed binary relay frame")
		return
	}
	// The frame header carries the raw destination; hex-encode it for
	// the registry lookup (DecodeBinaryRelay would validate the version
	// again — it is already checked above).
	dstID := hex.EncodeToString(frame[2:BinaryRelayHeader])
	payload := frame[BinaryRelayHeader:]
	dst := h.lookup(dstID)
	if dst == nil {
		if h.met != nil {
			h.met.RelayError()
		}
		h.reject(s.conn, &Envelope{To: dstID}, CodePeerOffline, "peer is not connected")
		return
	}
	var err error
	if dst.proto >= 2 {
		// Rewrite the header to carry the sender's id so the receiver
		// knows its peer without an envelope. The flags byte rides along
		// unchanged: 0 media, 1 side-channel tunnel (amendment 3) — the
		// receiver demultiplexes on it.
		out := make([]byte, BinaryRelayHeader+len(payload))
		out[0] = BinaryRelayVersion
		out[1] = frame[1]
		copy(out[2:], s.idHex())
		copy(out[BinaryRelayHeader:], payload)
		err = dst.conn.WriteBinary(out)
	} else {
		// Bridge to a v1 receiver: the exact envelope shape it always
		// got, base64 included.
		err = dst.conn.WriteEnvelope(&Envelope{
			V:    1,
			Type: TypeRelay,
			From: s.id,
			Payload: MustPayload(RelayPayload{
				Data: base64.StdEncoding.EncodeToString(payload),
			}),
		})
	}
	if err != nil {
		if h.met != nil {
			h.met.RelayError()
		}
		h.log.Warn("relay write failed", "from", s.id, "to", dst.id, "err", err)
		return
	}
	// Media bytes count toward the host's active-session view (the
	// admin panel). Only host-sent frames — the media direction — and
	// only media (flags 0): tunnel frames are counted as relay text
	// instead when they ride envelopes.
	if s.role == RoleHost && frame[1] == 0 {
		h.mu.Lock()
		if cur := h.sessions[s.id]; cur != nil && cur.controller == dst.id {
			cur.bytes += int64(len(frame))
		}
		h.mu.Unlock()
	}
	if h.met != nil {
		h.met.Relayed()
	}
}

// route dispatches one envelope from a registered session.
func (h *Hub) route(s *session, env *Envelope) {
	if env.Type == TypeReport {
		h.handleReport(s, env)
		return
	}
	if env.Type == TypePreview {
		h.deliverPreview(s, env)
		return
	}
	if !relayedTypes[env.Type] {
		if env.Type == TypeHello {
			h.reject(s.conn, env, CodeBadPayload, "already registered")
		} else {
			h.reject(s.conn, env, CodeUnknownType, "unknown message type "+env.Type)
		}
		return
	}
	if env.To == "" || env.To == s.id {
		h.reject(s.conn, env, CodeBadPayload, `relay requires a peer id in "to"`)
		return
	}
	dst := h.lookup(env.To)
	if dst == nil {
		if h.met != nil {
			h.met.RelayError()
		}
		h.reject(s.conn, env, CodePeerOffline, "peer is not connected")
		return
	}
	out := &Envelope{
		// The receiver's envelope version: nothing checks it today, but
		// strict future clients may.
		V:       dst.helloV,
		Type:    env.Type,
		ID:      env.ID,
		From:    s.id,
		Payload: env.Payload,
	}
	if err := dst.conn.WriteEnvelope(out); err != nil {
		if h.met != nil {
			h.met.RelayError()
		}
		h.log.Warn("relay write failed", "from", s.id, "to", dst.id, "err", err)
		return
	}
	h.trackRoute(s, dst, env)
	if h.met != nil {
		h.met.Relayed()
	}
}

// trackRoute keeps the per-host active-session view in step with what
// actually flowed. Controller→host traffic starts and ends sessions
// (offer, bye); host→controller traffic reports and fills them (ctrl
// session-ended, relay bytes). The session entry is keyed by host id.
func (h *Hub) trackRoute(s, dst *session, env *Envelope) {
	if s == nil || dst == nil {
		return
	}
	switch env.Type {
	case TypeOffer:
		if s.role != RoleController {
			return
		}
		var op OfferPayload
		_ = DecodePayload(env, &op) // malformed offers are rejected upstream
		transport := op.Transport
		if transport == "" {
			transport = "p2p"
		}
		h.mu.Lock()
		h.sessions[dst.id] = &deviceSession{controller: s.id, transport: transport, started: time.Now()}
		h.mu.Unlock()
	case TypeBye:
		if s.role != RoleController {
			return
		}
		h.mu.Lock()
		if cur := h.sessions[dst.id]; cur != nil && cur.controller == s.id {
			delete(h.sessions, dst.id)
		}
		h.mu.Unlock()
	case TypeCtrl:
		if s.role != RoleHost {
			return
		}
		var cp CtrlPayload
		if DecodePayload(env, &cp) != nil || cp.Event != CtrlEventSessionEnded {
			return
		}
		h.mu.Lock()
		// The host owns the session entry (s.id); dst is the controller.
		delete(h.sessions, s.id)
		h.mu.Unlock()
	case TypeRelay:
		if s.role != RoleHost {
			return
		}
		h.mu.Lock()
		if cur := h.sessions[s.id]; cur != nil && cur.controller == dst.id {
			cur.bytes += int64(len(env.Payload))
		}
		h.mu.Unlock()
	}
}

// handleReport consumes one agent session report (session audit). The
// reporter must be a host vouching for itself: Device must equal its
// authenticated connection id, controllers are rejected outright.
// Everything else is clamped to sane bounds — the payload is audit
// input, not trusted state.
func (h *Hub) handleReport(s *session, env *Envelope) {
	if s.role != RoleHost {
		h.reject(s.conn, env, CodeBadPayload, "only hosts report sessions")
		return
	}
	var rp SessionReportPayload
	if err := DecodePayload(env, &rp); err != nil {
		h.reject(s.conn, env, CodeBadPayload, "bad report payload")
		return
	}
	if rp.Kind != ReportKind {
		h.reject(s.conn, env, CodeBadPayload, "report kind must be "+ReportKind)
		return
	}
	if rp.Device != s.id || !deviceIDRe.MatchString(rp.Controller) {
		h.reject(s.conn, env, CodeBadPayload, "report identity mismatch")
		return
	}
	// Clamp: negative counters lie; absurd durations are capped at a
	// week (a crashed agent that never closed a session would only
	// under-report, never over-report, so this is just sanity).
	if rp.StartedAt <= 0 || rp.EndedAt < rp.StartedAt {
		h.reject(s.conn, env, CodeBadPayload, "report timestamps inverted")
		return
	}
	rp.DurationMS = min64(rp.DurationMS, 7*24*3600*1000)
	rp.BytesTX = max64(rp.BytesTX, -1)
	rp.InputEvents = max64(rp.InputEvents, 0)
	rp.InputBad = max64(rp.InputBad, 0)
	rp.Actions = max64(rp.Actions, 0)
	rp.Transfers = max64(rp.Transfers, 0)
	rp.Terms = max64(rp.Terms, 0)
	rp.Audios = max64(rp.Audios, 0)
	if h.reports == nil {
		return // no sink wired (tests): accepted and dropped
	}
	h.reports(rp)
}

// min64/max64 keep the report clamping readable.
func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func (h *Hub) lookup(id string) *session {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if s, ok := h.hosts[id]; ok {
		return s
	}
	return h.controllers[id]
}

// IsOnline reports whether a device currently has a live signaling session.
func (h *Hub) IsOnline(id string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, host := h.hosts[id]
	_, controller := h.controllers[id]
	return host || controller
}

// KickDevice drops the live signaling connection of a host device (admin
// revocation flow, ADR-008): the agent reconnects and then fails auth if
// its key was reset or its row deleted. Reports whether anyone was home.
func (h *Hub) KickDevice(id string) bool {
	h.mu.RLock()
	s := h.hosts[id]
	h.mu.RUnlock()
	if s == nil {
		return false
	}
	_ = s.conn.Close()
	h.log.Info("device kicked by admin", "device", id)
	return true
}

// DeviceSession returns the host's current view session, if the hub saw
// one start (offer) and not end yet (bye / session-ended / disconnect).
func (h *Hub) DeviceSession(id string) (SessionInfo, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	ds := h.sessions[id]
	if ds == nil {
		return SessionInfo{}, false
	}
	return SessionInfo{
		Controller: ds.controller,
		Transport:  ds.transport,
		Started:    ds.started,
		Bytes:      ds.bytes,
	}, true
}

// DeviceLogins returns the host's advertised login sessions (session
// targeting): who is logged on where, per the freshest hello. Nil when
// the device is offline or the host advertised nothing (non-Windows,
// or a pre-sessions agent build).
func (h *Hub) DeviceLogins(id string) []LoginSession {
	h.mu.RLock()
	defer h.mu.RUnlock()
	s, ok := h.hosts[id]
	if !ok || len(s.logins) == 0 {
		return nil
	}
	out := make([]LoginSession, len(s.logins))
	copy(out, s.logins)
	return out
}

// KickSession asks the host to end its active view session (admin
// action, ctrl event kick-session): the agent notifies the controller
// with the standard session-ended notice (reason "kicked by admin") and
// tears the session down while staying connected. The hub's view clears
// immediately so the panel never shows a phantom session for an agent
// that predates the kick event. Reports whether a session was active.
func (h *Hub) KickSession(id string) bool {
	h.mu.RLock()
	s := h.hosts[id]
	_, active := h.sessions[id]
	h.mu.RUnlock()
	if s == nil || !active {
		return false
	}
	h.mu.Lock()
	delete(h.sessions, id)
	h.mu.Unlock()
	_ = s.conn.WriteEnvelope(&Envelope{
		V:       ProtoVersion,
		Type:    TypeCtrl,
		Payload: MustPayload(CtrlPayload{Event: CtrlEventKickSession, Reason: "kicked by admin"}),
	})
	h.log.Info("session kicked by admin", "device", id)
	return true
}

// OnlineControllers is the number of live controller (web client)
// signaling sessions.
func (h *Hub) OnlineControllers() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.controllers)
}

// Preview asks the host for one device-list thumbnail (the admin plane
// polls it while the list is open) and waits for the agent's answer.
// One request per host is in flight at a time — a second concurrent
// caller gets an error instead of stacking captures on the agent. The
// wait caps a slow or busy agent; the reply correlates by request id.
func (h *Hub) Preview(id string, wait time.Duration) ([]byte, error) {
	if wait <= 0 {
		wait = 4 * time.Second
	}
	h.mu.Lock()
	s := h.hosts[id]
	if s == nil {
		h.mu.Unlock()
		return nil, ErrHostOffline
	}
	for _, p := range h.previews {
		if p.host == id {
			h.mu.Unlock()
			return nil, ErrPreviewBusy
		}
	}
	reqID := fmt.Sprintf("pv-%s-%d", id, time.Now().UnixNano())
	ch := make(chan previewResult, 1)
	h.previews[reqID] = &pendingPreview{host: id, ch: ch}
	h.mu.Unlock()

	err := func() error {
		h.mu.RLock()
		s := h.hosts[id] // re-check: it may have dropped between locks
		h.mu.RUnlock()
		if s == nil {
			return ErrHostOffline
		}
		return s.conn.WriteEnvelope(&Envelope{
			V:    ProtoVersion,
			Type: TypePreview,
			ID:   reqID,
		})
	}()
	if err == nil {
		select {
		case res := <-ch:
			h.mu.Lock()
			delete(h.previews, reqID)
			h.mu.Unlock()
			return res.jpeg, res.err
		case <-time.After(wait):
			err = ErrPreviewTimedOut
		}
	}
	h.mu.Lock()
	delete(h.previews, reqID)
	h.mu.Unlock()
	return nil, err
}

// deliverPreview routes one answered preview envelope to the waiting
// admin request (correlated by "to" = the request id). Late replies
// after a timeout find no waiter and are dropped.
func (h *Hub) deliverPreview(s *session, env *Envelope) {
	if s.role != RoleHost {
		return
	}
	var pp PreviewPayload
	if DecodePayload(env, &pp) != nil {
		return
	}
	h.mu.Lock()
	p := h.previews[env.To]
	h.mu.Unlock()
	if p == nil {
		return
	}
	if pp.Error != "" {
		p.ch <- previewResult{err: errors.New(pp.Error)}
		return
	}
	jpeg, err := base64.StdEncoding.DecodeString(pp.Data)
	if err != nil {
		p.ch <- previewResult{err: fmt.Errorf("bad preview data: %w", err)}
		return
	}
	p.ch <- previewResult{jpeg: jpeg}
}

// reject writes an error envelope back to conn, referencing the original
// message id when present. Write errors are ignored: the connection is dying
// anyway.
func (h *Hub) reject(conn Conn, orig *Envelope, code, msg string) {
	var id, to string
	if orig != nil {
		id = orig.ID
		to = orig.To
	}
	_ = conn.WriteEnvelope(&Envelope{
		V:       ProtoVersion,
		Type:    TypeError,
		ID:      id,
		Payload: MustPayload(ErrorPayload{Code: code, Message: msg, To: to}),
	})
}
