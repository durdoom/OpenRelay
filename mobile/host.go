package mobile

import (
	"context"
	crand "crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math/rand"
	"sync"
	"time"

	"openrelay/agent/client"
	"openrelay/agent/identity"
	"openrelay/agent/passcred"
	"openrelay/agent/session"
	"openrelay/internal/signaling"
	"openrelay/internal/version"
)

// EventListener receives lifecycle events from the Go core. Implemented
// in Kotlin via the gomobile binding (ADR-006 §3/§4).
type EventListener interface {
	// OnStatus reports the signaling state: StatusConnecting,
	// StatusOnline, or StatusOffline (shown on the home screen).
	OnStatus(state string)
	// OnShareRequested fires for each controller offer while no
	// MediaProjection grant is active; the app shows the Accept/Decline
	// prompt (ADR-006 §4) and answers with GrantConsent/DenyConsent.
	// nonce pairs this request with the answer.
	OnShareRequested(nonce string, from string)
	// OnSharingChanged reports share-session transitions; true is fired
	// when sharing is armed (projection granted), false when it fully
	// ended (controller bye, notification Stop, app stop) — the app
	// releases the projection and stops ShareService on false.
	OnSharingChanged(active bool)
}

// Status values passed to EventListener.OnStatus.
const (
	StatusConnecting = "connecting"
	StatusOnline     = "online"
	StatusOffline    = "offline"
)

// CtrlEventControlNote is the ctrl event the host sends when text
// injection is unavailable or a key is unsupported (ADR-006 §1: never
// silently dropped).
const CtrlEventControlNote = "control-note"

// consentTimeout bounds how long an incoming-request prompt may stay
// open before the offer is answered with a decline. A variable so tests
// can shorten it.
var consentTimeout = 30 * time.Second

// Host is the Android agent core: signaling session, media sessions, and
// the capture/injection seams. All methods are safe for concurrent use;
// gomobile binds them for the Kotlin host shell (ADR-006 §1).
type Host struct {
	serverURL string
	stateDir  string
	log       *slog.Logger
	dialer    client.Dialer

	id     *identity.Identity
	pw     string
	pwHash string

	fps     int32
	quality int32

	// adapter funnels session input events through the ADR-006 §1
	// mapping into the bound Kotlin Injector.
	adapter *gestureInjector

	mu       sync.Mutex
	listener EventListener
	executor ActionExecutor
	source   *frameSource
	mgr      *session.Manager
	sharing  bool
	control  bool
	noteFn   func(reason string)
	pending  map[string]chan bool

	cancel  context.CancelFunc
	ctx     context.Context
	running bool
}

// NewHost loads (or creates) the device identity and password under
// stateDir and returns an unstarted host. stateDir must be app-private
// (Android: context.getFilesDir()). The password is shown in the app and
// must be entered by the controller to start a session (ADR-005).
func NewHost(serverURL, stateDir, name string) (*Host, error) {
	return newHost(serverURL, stateDir, name, slog.Default(), nil)
}

func newHost(serverURL, stateDir, name string, log *slog.Logger, dialer client.Dialer) (*Host, error) {
	if serverURL == "" {
		return nil, fmt.Errorf("server URL is required")
	}
	if stateDir == "" {
		return nil, fmt.Errorf("state dir is required")
	}
	if name == "" {
		return nil, fmt.Errorf("device name is required")
	}
	id, err := identity.LoadOrCreate(stateDir, name)
	if err != nil {
		return nil, fmt.Errorf("identity: %w", err)
	}
	pw, pwHash, _, err := passcred.LoadOrCreate(stateDir)
	if err != nil {
		return nil, fmt.Errorf("password: %w", err)
	}
	h := &Host{
		serverURL: serverURL,
		stateDir:  stateDir,
		log:       log,
		dialer:    dialer,
		id:        id,
		pw:        pw,
		pwHash:    pwHash,
		fps:       15,
		quality:   70,
		pending:   make(map[string]chan bool),
	}
	h.adapter = newGestureInjector(h.frameSize, h.note, nil)
	return h, nil
}

// SetEventListener installs the Kotlin lifecycle listener. Call before Start.
func (h *Host) SetEventListener(l EventListener) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.listener = l
}

// SetActionExecutor installs the Kotlin actions implementation (ADR-006 §5).
func (h *Host) SetActionExecutor(x ActionExecutor) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.executor = x
}

// SetInjector installs the Kotlin gesture/text proxy implemented by
// ControlAccessibilityService and OpenRelayIme (ADR-006 §1). Without it
// key events answer with a control-note.
func (h *Host) SetInjector(b Injector) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.adapter.setSink(boundSink{b: b})
}

// SetFPS sets the capture frame rate (1..30, default 15). Optional.
func (h *Host) SetFPS(fps int32) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fps = clampInt32(fps, 1, 30)
}

// SetQuality sets the JPEG quality (1..100, default 70). Optional.
func (h *Host) SetQuality(q int32) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.quality = clampInt32(q, 1, 100)
}

// DeviceID returns the 32-hex device identity (sha256(pubkey)[:16]).
func (h *Host) DeviceID() string { return h.id.DeviceID }

// DeviceName returns the human-readable device name.
func (h *Host) DeviceName() string { return h.id.Name }

// Password returns the device password the controller must enter
// (ADR-005). The app displays it to the owner.
func (h *Host) Password() string { return h.pw }

// CoreVersion returns the shared Go core version.
func (h *Host) CoreVersion() string { return version.String() }

// Start begins the signaling session; the host reconnects with
// exponential backoff until Stop. Offers are consent-gated (ADR-006 §4).
func (h *Host) Start() error {
	h.mu.Lock()
	if h.running {
		h.mu.Unlock()
		return fmt.Errorf("host already running")
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.ctx, h.cancel, h.running = ctx, cancel, true
	h.log.Info("android host starting", "server", h.serverURL, "device", h.id.DeviceID,
		"name", h.id.Name, "mode", signaling.ModeAssisted)
	h.mu.Unlock()

	// Listener callbacks always run outside the lock: the Kotlin
	// implementation may call back into the host synchronously.
	h.withListener(func(l EventListener) { l.OnStatus(StatusConnecting) })
	go h.run(ctx)
	return nil
}

// Stop ends the signaling session and any active share and releases Go
// resources.
func (h *Host) Stop() {
	h.mu.Lock()
	if h.cancel != nil {
		h.cancel()
	}
	announce := h.stopSharingLocked()
	h.running = false
	h.mu.Unlock()

	h.withListener(func(l EventListener) { l.OnStatus(StatusOffline) })
	if announce {
		h.withListener(func(l EventListener) { l.OnSharingChanged(false) })
	}
}

// SetSharing reports the MediaProjection grant state (ADR-006 §4):
// true after the user accepted the system projection dialog (per-share
// consent), false when the share stops. controlEnabled reports whether
// the accessibility control service is on; input control requires it
// (ADR-006 §4). The active session is torn down on false.
func (h *Host) SetSharing(on, controlEnabled bool) {
	h.mu.Lock()
	var announce bool
	if !on {
		announce = h.stopSharingLocked()
		h.mu.Unlock()
	} else {
		h.control = controlEnabled
		h.source = newFrameSource()
		if h.mgr == nil {
			h.mgr = h.newManagerLocked()
		}
		h.log.Info("sharing armed", "control", controlEnabled)
		if !h.sharing {
			h.sharing = true
			announce = true
		}
		h.mu.Unlock()
	}
	if announce {
		h.withListener(func(l EventListener) { l.OnSharingChanged(on) })
	}
}

// StopSharing tears down the active share session (notification Stop
// action, in-app stop, controller bye — ADR-006 §2). Idempotent.
func (h *Host) StopSharing() {
	h.mu.Lock()
	announce := h.stopSharingLocked()
	h.mu.Unlock()
	if announce {
		h.withListener(func(l EventListener) { l.OnSharingChanged(false) })
	}
}

// GrantConsent releases a pending OnShareRequested with an accept. The
// app must also obtain the MediaProjection grant and call
// SetSharing(true, ...) — an accept without a grant is declined.
func (h *Host) GrantConsent(nonce string) { h.resolve(nonce, true) }

// DenyConsent releases a pending OnShareRequested with a decline
// (prompt declined or auto-expired on the app side, ADR-006 §4).
func (h *Host) DenyConsent(nonce string) { h.resolve(nonce, false) }

// Frame hands one RGBA_8888 frame from the Android capture pipeline to
// the Go core (ADR-006 §1). width/height are the logical frame size;
// rowStride/pixelStride come from Image.Plane.getRowStride/getPixelStride.
// pixelStride must be 4. Frames are latest-wins; the session pipeline
// picks them up at the configured fps.
func (h *Host) Frame(width, height, rowStride, pixelStride int32, data []byte) error {
	h.mu.Lock()
	src := h.source
	h.mu.Unlock()
	if src == nil {
		return fmt.Errorf("not sharing: no capture source")
	}
	return src.put(width, height, rowStride, pixelStride, data)
}

// HandleAction parses, validates, and dispatches one ADR-006 §5 action
// request (JSON) and returns the action-result JSON. apkCachePath is the
// cached APK file path for install-apk requests ("" = none available).
func (h *Host) HandleAction(data []byte, apkCachePath string) []byte {
	h.mu.Lock()
	log, ex := h.log, h.executor
	h.mu.Unlock()
	return dispatchAction(data, apkCachePath, log, ex)
}

// DispatchAction implements session.DeviceActions: §5 action envelopes
// arriving on the media DataChannel route here through the shared
// session core. The APK cache path is empty until file transfer lands —
// install-apk answers with an explicit error envelope until then
// (never silently, ADR-006 §5).
func (h *Host) DispatchAction(req []byte) []byte {
	h.mu.Lock()
	log, ex := h.log, h.executor
	h.mu.Unlock()
	return dispatchAction(req, "", log, ex)
}

// currentManager returns the live session manager, or nil.
func (h *Host) currentManager() *session.Manager {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.mgr
}

// frameSize returns the latest frame's pixel size for coordinate
// scaling (0, 0 before the first frame).
func (h *Host) frameSize() (int32, int32) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.source == nil {
		return 0, 0
	}
	return h.source.dims()
}

// note routes a control-note to the controller through the live
// signaling connection (ADR-006 §1: text injection is never silently
// dropped). Without a connection it only logs.
func (h *Host) note(reason string) {
	h.mu.Lock()
	send := h.noteFn
	h.mu.Unlock()
	if send != nil {
		send(reason)
		return
	}
	h.log.Warn("control-note (no session)", "reason", reason)
}

// withListener runs fn with the current listener outside the lock: the
// Kotlin implementation may call back into the host synchronously, and
// sync.Mutex is not reentrant.
func (h *Host) withListener(fn func(l EventListener)) {
	h.mu.Lock()
	l := h.listener
	h.mu.Unlock()
	if l != nil {
		fn(l)
	}
}

// newManagerLocked builds a fresh per-share session manager (ADR-006 §2:
// the projection grant IS the per-share consent, so AllowInput reflects
// the control service state at grant time). Mode is always assisted.
func (h *Host) newManagerLocked() *session.Manager {
	return session.NewManager(session.Config{
		PasswordHash:  h.pwHash,
		FPS:           int(h.fps),
		Quality:       int(h.quality),
		Log:           h.log,
		Source:        h.source,
		Injector:      h.adapter,
		DeviceActions: h,
		Mode:          signaling.ModeAssisted,
		AllowInput:    h.control,
	})
}

// stopSharingLocked tears down the share session and the capture bridge
// and reports whether a share was active (the caller announces the
// transition after unlocking). Caller holds mu.
func (h *Host) stopSharingLocked() bool {
	wasActive := h.sharing || h.mgr != nil || h.source != nil
	h.noteFn = nil
	if h.source != nil {
		h.source.stop() // unblock the capture loop before closing the session
		h.source = nil
	}
	if h.mgr != nil {
		h.mgr.CloseAll()
		h.mgr = nil
	}
	h.control = false
	if h.adapter != nil {
		h.adapter.reset() // fresh per-session state for the next share
	}
	h.denyAllPending()
	if wasActive {
		h.sharing = false
		h.log.Info("sharing stopped")
	}
	return wasActive
}

// registerPending creates a consent wait for one offer.
func (h *Host) registerPending() (string, chan bool) {
	nonce := newNonce()
	ch := make(chan bool, 1)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pending[nonce] = ch
	return nonce, ch
}

// resolve releases a pending consent wait. Unknown nonces are no-ops
// (late prompt answers after a timeout).
func (h *Host) resolve(nonce string, granted bool) {
	h.mu.Lock()
	ch, ok := h.pending[nonce]
	h.mu.Unlock()
	if ok {
		ch <- granted
	}
}

// denyAllPending declines every pending prompt (share stopped).
func (h *Host) denyAllPending() {
	for n, ch := range h.pending {
		ch <- false
		delete(h.pending, n)
	}
}

// dropPending removes a consumed nonce. Caller holds mu in handleOffer's
// flow — it takes the lock itself.
func (h *Host) dropPending(nonce string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.pending, nonce)
}

// run keeps the signaling session alive until ctx is cancelled,
// reconnecting with exponential backoff and ±20% jitter (desktop parity).
func (h *Host) run(ctx context.Context) {
	const initialBackoff, maxBackoff = time.Second, 30 * time.Second
	backoff := initialBackoff
	for {
		err := h.sessionOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		h.withListener(func(l EventListener) { l.OnStatus(StatusOffline) })
		h.log.Warn("signaling session ended; reconnecting", "err", err, "backoff", backoff.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(jitter(backoff)):
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// sessionOnce performs one connect → hello → (auth) → serve cycle using
// the shared transport (client.WSDialer) and protocol types. Offer
// handling differs from the desktop client only by the consent gate
// (ADR-006 §4); all media work is delegated to session.Manager.
func (h *Host) sessionOnce(ctx context.Context) error {
	dialer := h.dialer
	if dialer == nil {
		dialer = client.WSDialer{}
	}
	conn, err := dialer.Dial(ctx, h.serverURL)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer func() { _ = conn.Close() }()

	note := h.noteSender(conn)
	h.mu.Lock()
	h.noteFn = note
	hello := &signaling.Envelope{
		V:    signaling.ProtoVersion,
		Type: signaling.TypeHello,
		Payload: signaling.MustPayload(signaling.HelloPayload{
			Role:     signaling.RoleHost,
			DeviceID: h.id.DeviceID,
			Name:     h.id.Name,
			Platform: "android",
			Mode:     signaling.ModeAssisted, // always assisted (ADR-006 §4)
			PubKey:   pubKeyBase64(h.id),
			Proto:    signaling.ProtoVersion,
		}),
	}
	h.mu.Unlock()
	if err := conn.WriteEnvelope(hello); err != nil {
		return fmt.Errorf("send hello: %w", err)
	}

	envCh, errCh := readLoop(conn)
	sender := &lockedSender{conn: conn}

	select {
	case <-ctx.Done():
		return nil
	case err := <-errCh:
		return fmt.Errorf("read: %w", err)
	case env := <-envCh:
		switch env.Type {
		case signaling.TypeWelcome:
			var wp signaling.WelcomePayload
			if err := signaling.DecodePayload(env, &wp); err != nil {
				return fmt.Errorf("welcome payload: %w", err)
			}
			if err := h.answerChallenge(conn, &wp); err != nil {
				return err
			}
			h.log.Info("registered with server", "server", wp.Server, "device", wp.DeviceID)
			h.withListener(func(l EventListener) { l.OnStatus(StatusOnline) })
		case signaling.TypeError:
			var ep signaling.ErrorPayload
			if err := signaling.DecodePayload(env, &ep); err != nil {
				return fmt.Errorf("server rejected hello")
			}
			return fmt.Errorf("server rejected hello: %s %s", ep.Code, ep.Message)
		default:
			return fmt.Errorf("expected welcome, got %q", env.Type)
		}
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errCh:
			return fmt.Errorf("read: %w", err)
		case env := <-envCh:
			h.serveOne(ctx, sender, env)
		}
	}
}

// serveOne processes one post-welcome envelope.
func (h *Host) serveOne(ctx context.Context, sender *lockedSender, env *signaling.Envelope) {
	switch env.Type {
	case signaling.TypeOffer:
		h.handleOffer(ctx, env.From, env, sender.reply(env.From))
	case signaling.TypeICE:
		if mgr := h.currentManager(); mgr != nil {
			var ip signaling.ICESignalPayload
			if err := signaling.DecodePayload(env, &ip); err != nil {
				h.log.Debug("bad ice payload", "from", env.From, "err", err)
				return
			}
			mgr.HandleICE(env.From, ip)
		}
	case signaling.TypeBye:
		h.log.Info("peer ended session", "from", env.From)
		if mgr := h.currentManager(); mgr != nil {
			mgr.Drop(env.From)
		}
		h.StopSharing() // controller bye funnels into stopSharing (ADR-006 §2)
	case signaling.TypeAnswer, signaling.TypeCtrl:
		h.log.Info("ctrl received", "from", env.From, "type", env.Type, "payload", string(env.Payload))
	case signaling.TypeError:
		var ep signaling.ErrorPayload
		if err := signaling.DecodePayload(env, &ep); err != nil {
			h.log.Warn("undecodable error envelope", "err", err)
			return
		}
		h.log.Warn("server error", "code", ep.Code, "message", ep.Message)
	default:
		h.log.Warn("unknown message type", "type", env.Type)
	}
}

// handleOffer gates one controller offer behind the always-assisted
// consent prompt, then hands it to the session manager. While sharing,
// offers proceed directly (latest offer wins, desktop parity).
func (h *Host) handleOffer(ctx context.Context, from string, env *signaling.Envelope, reply session.Reply) {
	var op signaling.OfferPayload
	if err := signaling.DecodePayload(env, &op); err != nil {
		h.log.Warn("bad offer payload", "from", from, "err", err)
		denySession(reply, "bad-offer")
		return
	}
	if mgr := h.currentManager(); mgr != nil {
		mgr.HandleOffer(from, op, session.Sender{Reply: reply})
		return
	}

	// No projection grant yet: the user decides (ADR-006 §4).
	nonce, ch := h.registerPending()
	h.log.Info("offer pending consent", "from", from, "nonce", nonce)
	h.mu.Lock()
	listener := h.listener
	h.mu.Unlock()
	if listener != nil {
		listener.OnShareRequested(nonce, from)
	} else {
		h.resolve(nonce, false)
	}
	var granted bool
	select {
	case granted = <-ch:
	case <-time.After(consentTimeout):
	case <-ctx.Done():
	}
	h.dropPending(nonce)
	if !granted {
		h.log.Info("offer declined", "from", from, "granted", granted)
		denySession(reply, "declined")
		return
	}
	mgr := h.currentManager()
	if mgr == nil {
		// Accept without a projection grant: treat as declined.
		denySession(reply, "declined")
		return
	}
	mgr.HandleOffer(from, op, session.Sender{Reply: reply})
}

// answerChallenge signs the server challenge exactly like the desktop
// client (ADR-005).
func (h *Host) answerChallenge(conn signaling.Conn, wp *signaling.WelcomePayload) error {
	if wp.Challenge == "" {
		return nil // first use: TOFU registration, no challenge
	}
	msg := signaling.AuthMessage(wp.DeviceID, wp.Challenge)
	sig, err := h.id.Sign(msg)
	if err != nil {
		return fmt.Errorf("sign challenge: %w", err)
	}
	auth := &signaling.Envelope{
		V:    signaling.ProtoVersion,
		Type: signaling.TypeAuth,
		Payload: signaling.MustPayload(signaling.AuthPayload{
			Nonce: wp.Challenge,
			Sig:   base64.StdEncoding.EncodeToString(sig),
		}),
	}
	if err := conn.WriteEnvelope(auth); err != nil {
		return fmt.Errorf("send auth: %w", err)
	}
	h.log.Info("device authenticated (challenge signed)")
	return nil
}

// noteSender returns the control-note sender bound to conn (ADR-006 §1:
// text injection is never silently dropped). It becomes the mapper's
// note sink for the life of this connection.
func (h *Host) noteSender(conn signaling.Conn) func(reason string) {
	sender := &lockedSender{conn: conn}
	return func(reason string) {
		h.log.Warn("control-note sent", "reason", reason)
		_ = sender.send(&signaling.Envelope{
			V:       signaling.ProtoVersion,
			Type:    signaling.TypeCtrl,
			Payload: signaling.MustPayload(signaling.CtrlPayload{Event: CtrlEventControlNote, Reason: reason}),
		})
	}
}

// lockedSender serializes envelope writes on one connection (pion
// callbacks and the reader loop write concurrently, and a WebSocket
// allows one writer at a time) — same shape as agent/client.
type lockedSender struct {
	conn signaling.Conn
	mu   sync.Mutex
}

func (s *lockedSender) send(env *signaling.Envelope) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.WriteEnvelope(env)
}

// reply builds a session.Reply bound to one peer.
func (s *lockedSender) reply(to string) session.Reply {
	return func(typ string, payload any) error {
		return s.send(&signaling.Envelope{
			V:       signaling.ProtoVersion,
			Type:    typ,
			To:      to,
			Payload: signaling.MustPayload(payload),
		})
	}
}

// denySession answers an offer with a session-denied ctrl event.
func denySession(reply session.Reply, reason string) {
	_ = reply(signaling.TypeCtrl, signaling.CtrlPayload{
		Event:  signaling.CtrlEventSessionDenied,
		Reason: reason,
	})
}

// readLoop pumps envelopes from conn (mirrors agent/client.startReader).
func readLoop(conn signaling.Conn) (<-chan *signaling.Envelope, <-chan error) {
	envCh := make(chan *signaling.Envelope, 32)
	errCh := make(chan error, 1)
	go func() {
		for {
			msg, err := conn.Read()
			if err != nil {
				errCh <- err
				return
			}
			if msg.Binary {
				continue // inbound binary is reserved; never fatal
			}
			envCh <- msg.Env
		}
	}()
	return envCh, errCh
}

// jitter returns d with ±20% random variation to avoid reconnect
// stampedes (same curve as agent/client).
func jitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
}

// newNonce returns a random 16-hex-char consent nonce.
func newNonce() string {
	buf := make([]byte, 8)
	if _, err := crand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano()) // never happens
	}
	return hex.EncodeToString(buf)
}

// pubKeyBase64 returns the hello wire form of the device public key.
func pubKeyBase64(id *identity.Identity) string {
	s, err := id.PublicKeyBase64()
	if err != nil {
		return "" // identity validated at load; never happens
	}
	return s
}

func clampInt32(v, lo, hi int32) int32 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
