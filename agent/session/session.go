// Package session implements the agent side of a view session
// (ADR-003): accept a controller offer after a password check, run the
// WebRTC peer connection, and stream chunked JPEG frames over the "or1"
// DataChannel. One controller at a time; a new offer replaces the active
// session.
package session

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/pion/webrtc/v4"

	"openrelay/agent/audio"
	"openrelay/agent/capture"
	"openrelay/agent/files"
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
	// MaxWidth downscales frames wider than it before encoding (0 keeps
	// native resolution). The default 1920 turns a 2880-wide 200%-DPI
	// desktop into its logical 1440 — a quarter of the bytes per frame.
	MaxWidth int
	Log      *slog.Logger
	// Source overrides real screen capture (tests). nil = primary display.
	Source capture.Source
	// Peer overrides the pion peer connection (tests). nil = real.
	Peer PeerFactory
	// Injector applies controller input events (M2, ADR-004). nil = no
	// input control on this host.
	Injector input.Injector
	// DeviceActions, when set, receives {"kind":"action"} DataChannel
	// envelopes (ADR-006 §5) and returns the action-result JSON. Actions
	// are gated by the session password; they do not require input
	// consent — the executor owns its policy (allowlists, system
	// dialogs). nil disables actions; attempts still get an explicit
	// error envelope.
	DeviceActions DeviceActions
	// Files, when set, serves the or-files transfer channel (ADR-009
	// M4a): uploads land in the store's directory, downloads come from
	// it. Control-grade — requires the same consent as input injection.
	Files *files.Store
	// TermShell is the command line for the or-terminal channel (ADR-009
	// M4b), e.g. "powershell.exe -NoProfile". Empty disables the
	// terminal. Control-grade — requires the same consent as input
	// injection; the shell dies with the session.
	TermShell string
	// Audio, when set, constructs the or-audio loopback capture (ADR-009
	// M4c) on demand. Session-grade consent: starting a view session is
	// the authorization, and the host audit-logs every capture start.
	// nil disables the channel entirely.
	Audio audio.Provider
	// Mode is this device's mode: "managed" or "assisted" ("" = assisted).
	// Input control requires managed mode, or assisted + AllowInput.
	Mode string
	// AllowInput explicitly enables input on an assisted host (the
	// operator's informed consent at the console).
	AllowInput bool
}

// DeviceActions routes ADR-006 §5 device-action envelopes to the host
// executor. Implemented by the Android host core (mobile.DispatchAction);
// implementations must be safe for concurrent use.
type DeviceActions interface {
	DispatchAction(req []byte) (result []byte)
}

// maxActionBytes bounds one action envelope. Legitimate §5 actions
// (device-info, open-intent, show-notification, install manifests) are
// far smaller; the cap only stops junk before parsing.
const maxActionBytes = 64 * 1024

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
	peerID    string
	pc        *webrtc.PeerConnection
	dc        *webrtc.DataChannel                // set on controller-created or1; action replies
	video     atomic.Pointer[webrtc.DataChannel] // lossy or-video frames channel (optional)
	cancelMu  sync.Mutex                         // guards cancel: written by stream (OnOpen), read by closeLocked
	cancel    context.CancelFunc                 // stops the capture loop
	done      chan struct{}                      // closed when the capture loop exited
	remoteOK  bool
	pending   []webrtc.ICECandidateInit
	inputOK   bool // input control authorized for this session
	events    atomic.Int64
	bad       atomic.Int64 // malformed/injected-failed events
	actions   atomic.Int64 // §5 action envelopes received
	transfers atomic.Int64 // completed file transfers (up+down, ADR-009)
	terms     atomic.Int64 // terminal shells started (ADR-009 M4b)
	audios    atomic.Int64 // audio capture sessions (ADR-009 M4c)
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
	// The controller (offerer) creates the DataChannels; they show up
	// here while SetRemoteDescription applies the offer. Dispatch on the
	// label (ADR-009): unknown labels are ignored for forward
	// compatibility. Only "or1" owns the session reply channel and the
	// session lifetime.
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		m.log.Info("data channel created by controller", "from", from, "label", dc.Label())
		switch dc.Label() {
		case "or1":
			m.mu.Lock()
			act.dc = dc
			m.mu.Unlock()
			// Input events and §5 action envelopes arrive as text frames;
			// media is binary-only outbound (ADR-004). Registered before
			// open; events cannot arrive earlier.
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
		case "or-video":
			// Lossy frame channel (ADR-003): unordered, no retransmits —
			// congestion drops stale frames instead of queueing them.
			// No inbound traffic; just remember it for stream().
			act.video.Store(dc)
		case "or-files":
			if m.cfg.Files == nil {
				m.log.Debug("file transfer unsupported on this host", "from", from)
				return
			}
			if !act.inputOK {
				m.log.Warn("file transfer denied (input control disabled)", "from", from)
				if b, err := json.Marshal(&files.Control{Kind: "file-error", Error: "input-consent-required"}); err == nil {
					_ = dc.SendText(string(b))
				}
				return
			}
			m.serveFiles(act, dc)
		case "or-term":
			if m.cfg.TermShell == "" {
				m.log.Debug("terminal unsupported on this host", "from", from)
				return
			}
			if !act.inputOK {
				m.log.Warn("terminal denied (input control disabled)", "from", from)
				dc.OnOpen(func() { sendTermDenied(dc, "input-consent-required") })
				return
			}
			m.serveTerm(act, dc)
		case "or-audio":
			if m.cfg.Audio == nil {
				m.log.Debug("audio unsupported on this host", "from", from)
				return
			}
			m.serveAudio(act, dc)
		default:
			m.log.Debug("ignoring unknown data channel", "from", from, "label", dc.Label())
		}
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
// Frames go to the lossy or-video channel when the controller opened one
// (stale frames are dropped in flight instead of queueing behind slower
// ones), falling back to the reliable or1 channel otherwise. Frames are
// dropped whole when the DataChannel is congested (ADR-003), and JPEG
// quality adapts down under congestion, back up when the link is idle.
func (m *Manager) stream(act *activeSession, dc *webrtc.DataChannel) {
	ctx, cancel := context.WithCancel(context.Background())
	// act.cancel is written here (the view channel's OnOpen) and read in
	// closeLocked (session teardown) — these race, so both sides take
	// act.cancelMu. If teardown already ran (cancel published?), stop
	// the capture right away.
	act.cancelMu.Lock()
	if act.cancel != nil { // torn down while we were starting
		act.cancelMu.Unlock()
		cancel()
		return
	}
	act.cancel = cancel
	act.cancelMu.Unlock()
	enc := capture.NewEncoder(m.cfg.Quality)
	enc.MaxWidth = m.cfg.MaxWidth
	enc.KeyframeInterval = 2 * m.cfg.FPS
	var seq uint32
	var dropped uint64
	// Adaptive quality (RustDesk-style, JPEG flavor): congestion or a
	// busy send queue steps the quality down; an idle queue steps it back
	// toward the configured level. The floor keeps text readable.
	const (
		qFloor     = 30
		stepDown   = 10
		stepUp     = 5
		adaptEvery = 30 // ticks (~2 s at 15 fps)
		idleQueue  = 64 * 1024
		videoQueue = 512 * 1024
	)
	q := m.cfg.Quality
	var lastDropped uint64
	var ticks int
	// Frame channel: the lossy or-video when it is open, else or1.
	videoOut := func() *webrtc.DataChannel {
		if v := act.video.Load(); v != nil && v.ReadyState() == webrtc.DataChannelStateOpen {
			return v
		}
		return dc
	}
	// The overlay cursor: GDI capture never includes the pointer, so its
	// normalized position rides along as a text message whenever it moves
	// (best-effort; browsers without support ignore text frames).
	type cursorSource interface {
		CursorPos() (float64, float64, bool)
	}
	cs, hasCursor := m.src.(cursorSource)
	var lastCX, lastCY float64 = -1, -1

	go func() {
		defer close(act.done)
		_ = capture.Loop(ctx, m.src, m.cfg.FPS, enc, func(jpeg []byte) {
			out := videoOut()
			limit := m.cfg.BufferedAmountLimit
			if out != dc {
				limit = videoQueue
			}
			if out.BufferedAmount() > limit {
				dropped++
				return
			}
			ticks++
			if ticks%adaptEvery == 0 {
				switch {
				case dropped > lastDropped || out.BufferedAmount() > limit/4:
					if q > qFloor {
						q -= stepDown
					}
				case out.BufferedAmount() < idleQueue:
					if q < m.cfg.Quality {
						q += stepUp
					}
				}
				lastDropped = dropped
				enc.Quality = q
			}
			if hasCursor {
				if cx, cy, cok := cs.CursorPos(); cok && (cx != lastCX || cy != lastCY) {
					lastCX, lastCY = cx, cy
					_ = dc.SendText(`{"v":1,"type":"cursor","x":` +
						strconv.FormatFloat(cx, 'f', 4, 64) +
						`,"y":` + strconv.FormatFloat(cy, 'f', 4, 64) + `}`)
				}
			}
			if jpeg == nil {
				return // static screen; cursor update above was the payload
			}
			chunks, err := frames.Chunk(seq, jpeg)
			if err != nil {
				return
			}
			for _, c := range chunks {
				if err := out.Send(c); err != nil {
					return
				}
			}
			seq++
		})
		m.log.Info("capture loop stopped", "from", act.peerID, "frames", seq, "dropped", dropped, "quality", q)
	}()
}

// handleInput parses and applies one text-frame DataChannel message:
// either an ADR-006 §5 device-action envelope or an ADR-004 input event.
// Events are counted (even when denied) so the session-close log carries
// an audit trail (ADR-004).
func (m *Manager) handleInput(act *activeSession, data []byte) {
	if kind, ok := peekKind(data); ok && kind == "action" {
		m.handleAction(act, data)
		return
	}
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

// handleAction routes one §5 action envelope to the device executor and
// answers with its action-result on the same DataChannel. Actions are
// available inside the password-gated session without input consent: the
// executor owns its policy (allowlists, system dialogs).
func (m *Manager) handleAction(act *activeSession, data []byte) {
	act.actions.Add(1)
	if len(data) > maxActionBytes {
		act.bad.Add(1)
		m.log.Warn("action envelope too large", "from", act.peerID, "bytes", len(data))
		return // no reply to oversized junk
	}
	if m.cfg.DeviceActions == nil {
		act.bad.Add(1)
		m.log.Warn("device action unsupported on this host", "from", act.peerID)
		m.replyAction(act, []byte(`{"kind":"action-result","id":"","ok":false,"error":"actions-unsupported"}`))
		return
	}
	m.replyAction(act, m.cfg.DeviceActions.DispatchAction(data))
}

// replyAction writes one action-result text frame back to the controller.
func (m *Manager) replyAction(act *activeSession, result []byte) {
	m.mu.Lock()
	dc := act.dc
	m.mu.Unlock()
	if dc == nil || len(result) == 0 {
		return
	}
	if err := dc.SendText(string(result)); err != nil {
		m.log.Debug("action reply failed", "from", act.peerID, "err", err)
	}
}

// peekKind decodes only the envelope kind field. Input events and action
// envelopes share the text-framed channel; a frame without a parseable
// kind falls through to the input path for its error message.
func peekKind(data []byte) (string, bool) {
	var probe struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return "", false
	}
	return probe.Kind, probe.Kind != ""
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
	// Take the cancel lock: stream() may still be starting up on the
	// view channel's OnOpen goroutine. Publishing a cancel when stream
	// has not run yet makes stream() stop itself immediately.
	act.cancelMu.Lock()
	cancel := act.cancel
	started := cancel != nil // stream() published a real cancel → capture loop runs
	if !started {
		act.cancel = func() {} // stream will see this and self-stop
	}
	act.cancelMu.Unlock()
	if started {
		cancel()
	}
	// Wait for the capture loop only if it actually started: when ICE
	// never connected, OnOpen never fired, stream() never ran, and done
	// has no closer — waiting here would deadlock the manager (holding
	// mu) and wedge every later offer. That is exactly the failed-ICE
	// wedge seen in the field.
	if started && act.done != nil {
		<-act.done
	}
	m.log.Info("session closed",
		"from", act.peerID, "reason", reason,
		"input_events", act.events.Load(), "input_bad", act.bad.Load(),
		"actions", act.actions.Load(), "transfers", act.transfers.Load(),
		"term_sessions", act.terms.Load(), "audio_sessions", act.audios.Load(),
		"offers_rate_limited_total", m.rateLimited.Load())
	go func(pc *webrtc.PeerConnection) {
		_ = pc.Close()
	}(act.pc)
}
