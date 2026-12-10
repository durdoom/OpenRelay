// Package session implements the agent side of a view session
// (ADR-003): accept a controller offer after a password check, run the
// WebRTC peer connection, and stream chunked JPEG frames over the "or1"
// DataChannel. One controller at a time; a new offer replaces the active
// session.
package session

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/pion/webrtc/v4"

	"openrelay/agent/capture"
	"openrelay/agent/frames"
	"openrelay/agent/input"
	"openrelay/agent/passcred"
	"openrelay/internal/ratelimit"
	"openrelay/internal/signaling"
)

// Reply sends one signaling envelope back to the connecting controller.
// Implementations must be safe for concurrent use.
type Reply func(typ string, payload any) error

// PeerFactory builds a fresh peer connection; overridden in tests.
type PeerFactory func() (*webrtc.PeerConnection, error)

// Config tunes a Manager.
type Config struct {
	// PasswordHash is the argon2id PHC hash of the view-session password
	// (ADR-005). Empty disables sessions entirely. The M1/M2 PIN flag feeds
	// the same field.
	PasswordHash string
	FPS          int
	Quality      int
	// BufferedAmountLimit stops sending new frames once the DataChannel has
	// this many bytes queued; frames are dropped whole (never queued) past it.
	BufferedAmountLimit uint64
	Log                 *slog.Logger
	// Source overrides real screen capture (tests). nil = primary display.
	Source capture.Source
	// Peer overrides the pion peer connection (tests). nil = real.
	Peer PeerFactory
	// Injector applies controller input events (M2, ADR-004). nil = no
	// input control on this host.
	Injector input.Injector
	// Mode is this device's mode: "managed" or "assisted" ("" = assisted).
	// Input control requires managed mode, or assisted + AllowInput.
	Mode string
	// AllowInput explicitly enables input on an assisted host (the
	// operator's informed consent at the console).
	AllowInput bool
}

// Manager serializes session offers and owns the active media session.
type Manager struct {
	cfg  Config
	log  *slog.Logger
	src  capture.Source
	peer PeerFactory

	mu          sync.Mutex
	active      *activeSession
	offers      *ratelimit.Limiter // per-controller offer budget (ADR-007)
	rateLimited atomic.Int64
}

type activeSession struct {
	peerID   string
	pc       *webrtc.PeerConnection
	cancel   context.CancelFunc // stops the capture loop
	done     chan struct{}      // closed when the capture loop exited
	remoteOK bool
	pending  []webrtc.ICECandidateInit
	inputOK  bool // input control authorized for this session
	events   atomic.Int64
	bad      atomic.Int64 // malformed/injected-failed events
}

// NewManager builds a Manager with defaults for zero fields.
func NewManager(cfg Config) *Manager {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.FPS <= 0 {
		cfg.FPS = 15
	}
	if cfg.Quality <= 0 {
		cfg.Quality = 70
	}
	if cfg.BufferedAmountLimit == 0 {
		cfg.BufferedAmountLimit = 2 * 1024 * 1024
	}
	if cfg.Source == nil {
		cfg.Source = capture.ScreenSource{}
	}
	if cfg.Peer == nil {
		cfg.Peer = newPeer
	}
	if cfg.Mode == "" {
		cfg.Mode = signaling.ModeAssisted
	}
	m := &Manager{cfg: cfg, log: cfg.Log, src: cfg.Source, peer: cfg.Peer}
	// Offer budget (ADR-007): each controller may attempt 6 offers per
	// minute, burst 6 — hashing every offer costs ~100 ms of argon2id CPU,
	// so floods must die before verification. Deliberately counts failed
	// attempts too (guessing is not free).
	m.offers = ratelimit.New(6, 6, nil)
	return m
}

// inputAllowed reports whether input control may be enabled for sessions
// (ADR-004): managed mode, or assisted with explicit consent.
func (m *Manager) inputAllowed() bool {
	if m.cfg.Injector == nil {
		return false
	}
	if m.cfg.Mode == signaling.ModeManaged {
		return true
	}
	return m.cfg.AllowInput
}

// newPeer builds the production datachannel-only peer connection.
func newPeer() (*webrtc.PeerConnection, error) {
	return webrtc.NewPeerConnection(webrtc.Configuration{
		// M1 is LAN-only; host candidates suffice. STUN/TURN arrive with
		// domain mode and will be distributed via the welcome payload.
		ICEServers: []webrtc.ICEServer{},
	})
}

// HandleOffer processes one controller offer: verify the password, answer, and
// stream frames once the DataChannel opens. Any previous session is closed
// first (latest offer wins).
func (m *Manager) HandleOffer(from string, op signaling.OfferPayload, reply Reply) {
	m.mu.Lock()
	m.closeLocked("replaced by newer offer")

	// Offer budget check first: an over-budget controller costs nothing
	// (no argon2id, no peer connection).
	if !m.offers.Allow(from) {
		n := m.rateLimited.Add(1)
		m.mu.Unlock()
		m.log.Warn("offer rate-limited", "from", from, "total", n)
		_ = reply(signaling.TypeCtrl, signaling.CtrlPayload{
			Event:  signaling.CtrlEventSessionDenied,
			Reason: "rate-limited",
		})
		return
	}

	if m.cfg.PasswordHash != "" && passcred.Verify(m.cfg.PasswordHash, op.Password) != nil {
		m.mu.Unlock()
		m.log.Warn("session denied: bad device password", "from", from)
		_ = reply(signaling.TypeCtrl, signaling.CtrlPayload{
			Event:  signaling.CtrlEventSessionDenied,
			Reason: "bad-password",
		})
		return
	}

	pc, err := m.peer()
	if err != nil {
		m.mu.Unlock()
		m.log.Warn("peer connection failed", "from", from, "err", err)
		_ = reply(signaling.TypeCtrl, signaling.CtrlPayload{
			Event:  signaling.CtrlEventSessionDenied,
			Reason: "peer-failed",
		})
		return
	}

	act := &activeSession{peerID: from, pc: pc, done: make(chan struct{})}
	act.inputOK = m.inputAllowed()
	m.active = act

	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			return // gathering complete
		}
		if err := reply(signaling.TypeICE, signaling.ICESignalPayload{
			Candidate: c.ToJSON().Candidate,
		}); err != nil {
			m.log.Debug("ice reply failed", "err", err)
		}
	})
	pc.OnICEConnectionStateChange(func(st webrtc.ICEConnectionState) {
		switch st {
		case webrtc.ICEConnectionStateFailed, webrtc.ICEConnectionStateDisconnected, webrtc.ICEConnectionStateClosed:
			m.log.Info("ice connection ended", "from", from, "state", st.String())
			m.Drop(from)
		}
	})
	// The controller (offerer) creates the "or1" DataChannel; it shows up
	// here while SetRemoteDescription applies the offer.
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		m.log.Info("data channel created by controller", "from", from, "label", dc.Label())
		// Input events arrive as text frames; media is binary-only
		// outbound (ADR-004). Registered before open; events cannot arrive
		// earlier.
		dc.OnMessage(func(msg webrtc.DataChannelMessage) {
			if !msg.IsString {
				return
			}
			m.handleInput(act, msg.Data)
		})
		dc.OnOpen(func() {
			m.log.Info("data channel open; streaming", "from", from)
			if act.inputOK {
				m.log.Warn("INPUT CONTROL ENABLED: controller may move the mouse and type",
					"from", from, "mode", m.cfg.Mode, "consent", m.cfg.Mode == signaling.ModeManaged)
			}
			m.stream(act, dc)
		})
		dc.OnClose(func() {
			m.log.Info("data channel closed", "from", from)
			m.Drop(from)
		})
	})

	if err := pc.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  op.SDP,
	}); err != nil {
		m.mu.Unlock()
		m.log.Warn("bad offer sdp", "from", from, "err", err)
		m.Drop(from)
		_ = reply(signaling.TypeCtrl, signaling.CtrlPayload{
			Event:  signaling.CtrlEventSessionDenied,
			Reason: "bad-sdp",
		})
		return
	}
	m.flushPendingLocked(act)

	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		m.mu.Unlock()
		m.log.Warn("create answer failed", "from", from, "err", err)
		m.Drop(from)
		return
	}
	if err := pc.SetLocalDescription(answer); err != nil {
		m.mu.Unlock()
		m.log.Warn("set local description failed", "from", from, "err", err)
		m.Drop(from)
		return
	}
	m.mu.Unlock()

	if err := reply(signaling.TypeAnswer, signaling.AnswerPayload{SDP: answer.SDP}); err != nil {
		m.log.Warn("answer reply failed", "from", from, "err", err)
		m.Drop(from)
	}
}

// stream runs the capture→encode→chunk→send loop until the session ends.
// Frames are dropped whole when the DataChannel is congested (ADR-003).
func (m *Manager) stream(act *activeSession, dc *webrtc.DataChannel) {
	ctx, cancel := context.WithCancel(context.Background())
	act.cancel = cancel
	enc := capture.NewEncoder(m.cfg.Quality)
	var seq uint32
	var dropped uint64

	go func() {
		defer close(act.done)
		_ = capture.Loop(ctx, m.src, m.cfg.FPS, enc, func(jpeg []byte) {
			if dc.BufferedAmount() > m.cfg.BufferedAmountLimit {
				dropped++
				return
			}
			chunks, err := frames.Chunk(seq, jpeg)
			if err != nil {
				return
			}
			for _, c := range chunks {
				if err := dc.Send(c); err != nil {
					return
				}
			}
			seq++
		})
		m.log.Info("capture loop stopped", "from", act.peerID, "frames", seq, "dropped", dropped)
	}()
}

// handleInput parses and applies one text-frame input event. Events are
// counted (even when denied) so the session-close log carries an audit
// trail (ADR-004).
func (m *Manager) handleInput(act *activeSession, data []byte) {
	ev, err := input.ParseEvent(data)
	if err != nil {
		act.bad.Add(1)
		m.log.Debug("bad input event", "from", act.peerID, "err", err)
		return
	}
	if !act.inputOK {
		act.bad.Add(1)
		m.log.Warn("input event denied (input control disabled)", "from", act.peerID, "kind", ev.Kind)
		return
	}
	act.events.Add(1)
	if err := m.cfg.Injector.Inject(ev); err != nil {
		act.bad.Add(1)
		m.log.Debug("inject failed", "from", act.peerID, "kind", ev.Kind, "err", err)
	}
}

// HandleICE adds a controller candidate to the active session. Candidates
// that arrive before the remote description are queued.
func (m *Manager) HandleICE(from string, cand signaling.ICESignalPayload) {
	m.mu.Lock()
	defer m.mu.Unlock()
	act := m.active
	if act == nil || act.peerID != from {
		return
	}
	init := webrtc.ICECandidateInit{Candidate: cand.Candidate}
	if !act.remoteOK {
		act.pending = append(act.pending, init)
		return
	}
	if err := act.pc.AddICECandidate(init); err != nil {
		m.log.Debug("add ice candidate failed", "from", from, "err", err)
	}
}

func (m *Manager) flushPendingLocked(act *activeSession) {
	act.remoteOK = true
	for _, init := range act.pending {
		if err := act.pc.AddICECandidate(init); err != nil {
			m.log.Debug("flush pending ice failed", "err", err)
		}
	}
	act.pending = nil
}

// Drop ends the session with the given peer (idempotent, safe from any
// goroutine).
func (m *Manager) Drop(peerID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil || m.active.peerID != peerID {
		return
	}
	m.closeLocked("peer ended session")
}

// CloseAll ends any active session (used when the signaling connection
// dies: the peer can no longer be reached through it).
func (m *Manager) CloseAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		return
	}
	m.closeLocked("signaling connection ended")
}

// closeLocked tears down the active session (caller holds mu). The pc
// close runs in a separate goroutine: it can fire OnClose callbacks that
// call back into Drop.
func (m *Manager) closeLocked(reason string) {
	act := m.active
	if act == nil {
		return
	}
	m.active = nil
	if act.cancel != nil {
		act.cancel()
	}
	if act.done != nil {
		<-act.done
	}
	m.log.Info("session closed",
		"from", act.peerID, "reason", reason,
		"input_events", act.events.Load(), "input_bad", act.bad.Load(),
		"offers_rate_limited_total", m.rateLimited.Load())
	go func(pc *webrtc.PeerConnection) {
		_ = pc.Close()
	}(act.pc)
}
