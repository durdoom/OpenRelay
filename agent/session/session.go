// Package session implements the agent side of a view session
// (ADR-003): accept a controller offer (the hub gates access via
// admin-minted controller tokens, ADR-012), run the WebRTC peer
// connection, and stream chunked JPEG frames over the "or1"
// DataChannel. One controller at a time; a new offer replaces the active
// session.
package session

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"

	"openrelay/agent/audio"
	"openrelay/agent/capture"
	"openrelay/agent/files"
	"openrelay/agent/frames"
	"openrelay/agent/input"
	"openrelay/agent/worker"
	"openrelay/internal/ratelimit"
	"openrelay/internal/signaling"
)

// Reply sends one signaling envelope back to the connecting controller.
// Implementations must be safe for concurrent use.
type Reply func(typ string, payload any) error

// Sender is the outbound path to one connecting controller. Reply sends
// signaling envelopes; ReplyBinary, when non-nil, sends raw binary relay
// frames (protocol 2, EncodeBinaryRelay) — the hub negotiated binary
// framing for this connection. nil means the hub predates binary frames
// and callers fall back to JSON envelopes. ReplyChan, when non-nil,
// sends chan-flagged binary relay frames (EncodeChanRelay, ADR-010
// amendment 3) for the side-channel tunnel. All must be safe for
// concurrent use.
type Sender struct {
	Reply       Reply
	ReplyBinary func(data []byte) error
	ReplyChan   func(ch string, data []byte) error
}

// PeerFactory builds a fresh peer connection; overridden in tests.
type PeerFactory func() (*webrtc.PeerConnection, error)

// Config tunes a Manager.
type Config struct {
	// FPS is the target stream frame rate.
	FPS     int
	Quality int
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
	// Helper, when set, spawns capture helpers inside foreign login
	// sessions (session targeting): an offer with a non-default session
	// id streams that session's desktop through it. nil = console only.
	Helper HelperSpawner
	// Integrity is the process mandatory-label RID (8192 medium, 12288
	// high, 16384 system; 0 unknown). UIPI silently drops SendInput into
	// elevated targets from a medium-IL process, so the controller's
	// HUD warns when input into elevated windows is unavailable.
	Integrity uint32
	// DeviceActions, when set, receives {"kind":"action"} DataChannel
	// envelopes (ADR-006 §5) and returns the action-result JSON. Actions
	// do not require input consent — the executor owns its policy (allowlists, system
	// dialogs). nil disables actions; attempts still get an explicit
	// error envelope.
	DeviceActions DeviceActions
	// Clipboard, when set, serves {"kind":"clipboard"} envelopes: the
	// controller pastes text into the host and fetches the host text
	// back (text only, size-capped). Control-grade — requires the same
	// consent as input injection. nil answers clipboard-unsupported.
	Clipboard Clipboard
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
	// DeviceID is this agent's device id (sha256(pubkey)[:16]); it goes
	// into session-audit reports. Empty disables reporting (mobile host,
	// tests).
	DeviceID string
	// MaxSessionDur hard-ends every session after this wall-clock span
	// (ADR-013). 0 = unlimited (the historical behavior). The controller
	// gets one "session-ended" ctrl event (reason max-duration) first.
	MaxSessionDur time.Duration
	// IdleTimeout ends a session that has seen no controller activity
	// (input events, actions, clipboard) for this long (ADR-013). A
	// passive viewer IS idle by definition — moving your mouse locally
	// does not reach the host. 0 = off.
	IdleTimeout time.Duration
	// LimitTick is the limit-watcher's check interval (test hook; 0 =
	// 15 s — the check compares wall-clock deadlines, so the tick only
	// bounds detection latency).
	LimitTick time.Duration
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

// Clipboard is the host text clipboard for {"kind":"clipboard"}
// envelopes: SetText pastes controller text into the host, ReadText
// fetches the host text for the controller (stream clipboard sync).
// Implemented by the platform package (agent/clipboard); fake in tests.
type Clipboard interface {
	ReadText() (string, error)
	WriteText(text string) error
}

// frameCtl is the cross-goroutine control surface of the active
// stream's encoder: a local capture.Encoder on the console path, a
// pipe-forwarding adapter (foreignCtl) on the foreign-session path.
type frameCtl interface {
	RequestKeyframe()
	Invalidate()
	LossBurst(d time.Duration)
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

	// reportSink delivers the session-audit record when a session ends
	// (session.Client wires it to a "report" envelope, gated on the
	// hub's welcome capability). Guarded by reportMu; best-effort.
	reportMu   sync.Mutex
	reportSink func(SessionReport) error
}

// SessionReport is the agent's account of one finished session; it goes
// on the wire as-is (signaling.SessionReportPayload).
type SessionReport = signaling.SessionReportPayload

// SetReportSink installs the audit sink; nil disables reporting. Safe
// for concurrent use; callers may swap it between signaling reconnects.
func (m *Manager) SetReportSink(fn func(SessionReport) error) {
	m.reportMu.Lock()
	m.reportSink = fn
	m.reportMu.Unlock()
}

type activeSession struct {
	peerID     string
	reply      Reply                              // ctrl envelopes back to this controller (limits, ADR-13)
	pc         *webrtc.PeerConnection             // nil for relay-transport sessions (ADR-010)
	dc         *webrtc.DataChannel                // set on controller-created or1; action replies
	video      atomic.Pointer[webrtc.DataChannel] // lossy or-video frames channel (optional)
	relay      Sender                             // hub-relay transport: persistent outbound path (ADR-010)
	enc        atomic.Pointer[frameCtl]           // this stream's keyframe/invalidate controls
	startedAt  time.Time                          // accept time (session audit)
	transport  string                             // "relay" or "p2p" (session audit)
	relayBytes atomic.Int64                       // outbound media bytes on the relay path
	// helper is the foreign-session capture pipe (session targeting);
	// nil on the console fast path. Displays mirrors its display list
	// (the answer's selector snapshot).
	helper   *worker.Helper
	displays []signaling.DisplayInfo
	// lastActivity is the unix-nano stamp of the newest deliberate
	// controller action (input event, action, clipboard) — the idle
	// limit's clock (ADR-013). Stream keepalives (keyframes, perf) do
	// not count: a passive viewer is idle by definition.
	lastActivity atomic.Int64
	cancelMu     sync.Mutex         // guards cancel: written by stream (OnOpen), read by closeLocked
	cancel       context.CancelFunc // stops the capture loop
	done         chan struct{}      // closed when the capture loop exited
	remoteOK     bool
	pending      []webrtc.ICECandidateInit
	inputOK      bool // input control authorized for this session
	events       atomic.Int64
	bad          atomic.Int64 // malformed/injected-failed events
	actions      atomic.Int64 // §5 action envelopes received
	transfers    atomic.Int64 // completed file transfers (up+down, ADR-009)
	terms        atomic.Int64 // terminal shells started (ADR-009 M4b)
	audios       atomic.Int64 // audio capture sessions (ADR-009 M4c)
	// lastTS is the newest echoed input timestamp (HUD round trip).
	lastTS atomic.Int64
	// lastInject is the agent-clock unix-milli stamp of the newest
	// successful input injection; the perf envelope diffs it against
	// frame time to report the input→frame leg (HUD profiling).
	lastInject atomic.Int64
	// tilesOK: the controller announced tile-delta support
	// ({"kind":"proto","tiles":1}) — the stream encoder may ship ORT1
	// tile frames. Session-scoped, so a stale client keeps getting
	// full JPEGs even against this agent.
	tilesOK atomic.Bool
	// files: the or-files channel handler — p2p DataChannel or relay
	// tunnel (ADR-010 amendment 3). Set by serveFiles, cleared when the
	// session tears down.
	files atomic.Pointer[filesState]
	// termSt / audioSt: the or-term and or-audio handlers, same split.
	termSt  atomic.Pointer[termState]
	audioSt atomic.Pointer[audioState]
	// wake pokes the capture loop: input just landed on the host, so
	// show the reaction immediately instead of waiting for the next
	// idle tick (capacity 1, non-blocking send — coalesced).
	wake chan struct{}
	// Multi-monitor (roadmap): sw is the display-switchable capture
	// source the stream loop reads (built at offer time); geo remaps
	// mouse input from the shown display's fractions into the
	// virtual-desktop injection space; dispIdx mirrors the display the
	// host currently captures (switch echoes).
	sw      *switchSource
	geo     atomic.Pointer[dispGeo]
	dispIdx atomic.Int64
	// kfMu guards kfTimes: recent keyframe-request stamps. Requests
	// piling up inside lossWindow mean the link drops frames, so the
	// encoder's keyframe floor is shortened for lossBoostFor — recovery
	// stops depending on a request round-trip per lost frame.
	kfMu    sync.Mutex
	kfTimes []time.Time
}

// wakeInput nudges the capture loop after host-side activity (an
// injected input event, a pasted clipboard). Non-blocking: when the
// loop is already capturing, one pending poke is enough. Foreign
// sessions poke the helper's capture loop through the pipe instead.
func (act *activeSession) wakeInput() {
	if act.helper != nil {
		act.helper.Wake()
		return
	}
	if act.wake == nil {
		return // tests may construct sessions without a loop
	}
	select {
	case act.wake <- struct{}{}:
	default:
	}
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
		cfg.Source = capture.NewSource()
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

// HandleOffer processes one controller offer, answers, and streams
// frames once the DataChannel opens. Any previous session is closed
// first (latest offer wins). View access is gated upstream: the hub
// only relays offers from controllers holding a valid admin-minted
// token (ADR-012) — the per-device password is gone (owner decision,
// 2026-12-14).
func (m *Manager) HandleOffer(from string, op signaling.OfferPayload, snd Sender) {
	reply := snd.Reply
	m.mu.Lock()
	m.closeLocked("replaced by newer offer")

	// Offer budget check first: an over-budget controller costs nothing
	// (no peer connection).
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

	// Multi-monitor (roadmap): the offer names the display to capture.
	// An out-of-range request denies the session instead of silently
	// streaming a different screen than the selector promised.
	// Session targeting (roadmap): an explicit session id routes the
	// offer at a foreign login session — a capture helper streams THAT
	// session's desktop; empty / "console" keeps the default view.
	var ch displayChoice
	var helper *worker.Helper
	if op.Session != "" && op.Session != "console" {
		target, _, rerr := ResolveSession(op.Session)
		if rerr != nil {
			m.mu.Unlock()
			m.log.Warn("offer denied: session", "from", from, "session", op.Session, "err", rerr)
			_ = reply(signaling.TypeCtrl, signaling.CtrlPayload{
				Event:  signaling.CtrlEventSessionDenied,
				Reason: "no-session",
			})
			return
		}
		if m.cfg.Helper == nil {
			m.mu.Unlock()
			_ = reply(signaling.TypeCtrl, signaling.CtrlPayload{
				Event:  signaling.CtrlEventSessionDenied,
				Reason: "sessions-unsupported",
			})
			return
		}
		h, herr := m.cfg.Helper.Ensure(context.Background(), op.Session, target)
		if herr != nil {
			m.mu.Unlock()
			m.log.Warn("offer denied: helper", "from", from, "session", op.Session, "err", herr)
			_ = reply(signaling.TypeCtrl, signaling.CtrlPayload{
				Event:  signaling.CtrlEventSessionDenied,
				Reason: denyReason(herr),
			})
			return
		}
		ch = foreignDisplayChoice(h, op.Display)
		if ch.idx < 0 {
			h.Close()
			m.mu.Unlock()
			m.log.Warn("offer denied: bad foreign display", "from", from, "display", op.Display)
			_ = reply(signaling.TypeCtrl, signaling.CtrlPayload{
				Event:   signaling.CtrlEventSessionDenied,
				Reason:  "no-display",
				Display: op.Display,
			})
			return
		}
		helper = h
	} else {
		var derr error
		ch, derr = pickDisplay(m.src, op.Display)
		if derr != nil {
			m.mu.Unlock()
			m.log.Warn("offer denied: bad display", "from", from, "display", op.Display, "err", derr)
			_ = reply(signaling.TypeCtrl, signaling.CtrlPayload{
				Event:   signaling.CtrlEventSessionDenied,
				Reason:  "no-display",
				Display: op.Display,
			})
			return
		}
	}

	// Relay transport (ADR-010): the controller asked to skip WebRTC and
	// pull the media through the hub — for VPN/NAT topologies where ICE
	// cannot connect. The Reply lives as long as the signaling
	// connection, so the capture loop streams through it; a dead socket
	// fails the writes and ends the session.
	if op.Transport == signaling.TransportRelay {
		act := &activeSession{
			peerID: from, done: make(chan struct{}), relay: snd, reply: snd.Reply,
			wake: make(chan struct{}, 1), startedAt: time.Now(), transport: "relay",
			helper: helper, displays: ch.displays,
		}
		if ch.src != nil {
			act.sw = &switchSource{cur: ch.src}
		}
		act.lastActivity.Store(time.Now().UnixNano())
		act.inputOK = m.inputAllowed()
		if ch.geo != nil {
			act.geo.Store(ch.geo)
		}
		act.dispIdx.Store(int64(ch.idx))
		m.active = act
		m.mu.Unlock()
		m.limitWatch(act)
		m.log.Info("relay session accepted", "from", from, "display", ch.idx)
		if act.inputOK {
			m.log.Warn("INPUT CONTROL ENABLED: controller may move the mouse and type",
				"from", from, "mode", m.cfg.Mode,
				"consent", m.cfg.Mode == signaling.ModeManaged, "transport", "relay")
		}
		if err := reply(signaling.TypeAnswer, signaling.AnswerPayload{
			Transport: signaling.TransportRelay,
			Display:   ch.idx,
			Displays:  ch.displays,
		}); err != nil {
			m.log.Warn("relay answer failed", "from", from, "err", err)
			m.Drop(from)
			return
		}
		// Side channels over the tunnel (ADR-010 amendment 3): files,
		// terminal and audio ride the same relay path as the media; the
		// nil DataChannel selects the tunnel sink. Consent gates move
		// into the handlers (start-time) — the tunnel has no channel
		// creation moment to gate at. Audio always mounts so an
		// unsupported host still answers the chan-open with a denial.
		if m.cfg.Files != nil {
			m.serveFiles(act, nil)
		}
		if m.cfg.TermShell != "" {
			m.serveTerm(act, nil)
		}
		m.serveAudio(act, nil)
		m.stream(act, relaySink{snd, &act.relayBytes})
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

	act := &activeSession{
		peerID: from, pc: pc, done: make(chan struct{}), reply: reply,
		wake: make(chan struct{}, 1), startedAt: time.Now(), transport: "p2p",
		helper: helper, displays: ch.displays,
	}
	if ch.src != nil {
		act.sw = &switchSource{cur: ch.src}
	}
	act.lastActivity.Store(time.Now().UnixNano())
	act.inputOK = m.inputAllowed()
	if ch.geo != nil {
		act.geo.Store(ch.geo)
	}
	act.dispIdx.Store(int64(ch.idx))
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
			m.dropIfCurrent(act)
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
				m.stream(act, dcSink{dc})
			})
			dc.OnClose(func() {
				m.log.Info("data channel closed", "from", from)
				m.dropIfCurrent(act)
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
			// The consent gate lives in startShell: it answers
			// term-denied (input-consent-required) on open instead of
			// starting a shell.
			m.serveTerm(act, dc)
		case "or-audio":
			if m.cfg.Audio == nil {
				m.log.Debug("audio unsupported on this host", "from", from)
				return
			}
			if act.helper != nil {
				// v1 boundary (session targeting): loopback capture runs
				// on the console session only; a foreign-session view is
				// video+input, no host audio.
				m.log.Debug("audio unsupported in foreign session", "from", from)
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

	m.limitWatch(act)
	if err := reply(signaling.TypeAnswer, signaling.AnswerPayload{
		SDP:      answer.SDP,
		Display:  ch.idx,
		Displays: ch.displays,
	}); err != nil {
		m.log.Warn("answer reply failed", "from", from, "err", err)
		m.Drop(from)
	}
}

// mediaSink is where the capture loop writes: a DataChannel (p2p) or the
// signaling relay (ADR-010).
type mediaSink interface {
	Send(b []byte) error
	SendText(s string) error
	// BufferedAmount reports queued-but-unsent bytes (0 for the relay:
	// WebSocket writes block on TCP backpressure instead of queueing,
	// which throttles the capture loop directly).
	BufferedAmount() uint64
}

// dcSink adapts a DataChannel to mediaSink.
type dcSink struct{ dc *webrtc.DataChannel }

func (s dcSink) Send(b []byte) error     { return s.dc.Send(b) }
func (s dcSink) SendText(t string) error { return s.dc.SendText(t) }
func (s dcSink) BufferedAmount() uint64  { return s.dc.BufferedAmount() }

// relaySink adapts a session Sender to mediaSink: chunks and cursor/input
// text travel as relay envelopes through the hub (ADR-010). Binary chunks
// use ReplyBinary when the hub negotiated protocol 2 — no JSON, no base64
// on the hottest path; the JSON envelope remains the fallback for older
// hubs. bytes counts outbound media for the session audit; nil skips
// counting (tests).
type relaySink struct {
	snd   Sender
	bytes *atomic.Int64
}

func (s relaySink) Send(b []byte) error {
	if s.bytes != nil {
		s.bytes.Add(int64(len(b)))
	}
	if s.snd.ReplyBinary != nil {
		return s.snd.ReplyBinary(b)
	}
	return s.snd.Reply(signaling.TypeRelay, signaling.RelayPayload{
		Data: base64.StdEncoding.EncodeToString(b),
	})
}

func (s relaySink) SendText(t string) error {
	return s.snd.Reply(signaling.TypeRelay, signaling.RelayPayload{Text: t})
}

func (s relaySink) BufferedAmount() uint64 { return 0 }

// videoQueueLimit backs the lossy or-video channel (ADR-003): stale
// frames are dropped once this much is queued — roughly 3-4 downscaled
// frames, versus ~6 on the old full-resolution stream.
const videoQueueLimit = 512 * 1024

// frameSink picks the outbound path for frame bytes: the lossy or-video
// channel when it is open, else the reliable or1 (p2p), else the relay.
// It also returns the congestion limit that applies to that path.
func (act *activeSession) frameSink(defaultSink mediaSink, defaultLimit uint64) (mediaSink, uint64) {
	if act.relay.Reply != nil {
		return relaySink{act.relay, &act.relayBytes}, defaultLimit
	}
	if v := act.video.Load(); v != nil && v.ReadyState() == webrtc.DataChannelStateOpen {
		return dcSink{v}, videoQueueLimit
	}
	return defaultSink, defaultLimit
}

// stream runs the capture→encode→chunk→send loop until the session ends.
// Frames go to the lossy or-video channel when the controller opened one
// (stale frames are dropped in flight instead of queueing behind slower
// ones), falling back to the reliable or1 channel otherwise. Frames are
// dropped whole when the DataChannel is congested (ADR-003), and JPEG
// quality adapts down under congestion, back up when the link is idle.
// Foreign sessions (session targeting) pump helper frames instead of
// running the local capture loop; the publish path is shared.
func (m *Manager) stream(act *activeSession, defaultSink mediaSink) {
	m.log.Info("stream starting", "from", act.peerID, "relay", act.relay.Reply != nil,
		"fps", m.cfg.FPS, "foreign", act.helper != nil)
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

	pub := m.newFramePub(act, defaultSink)

	if act.helper != nil {
		// Foreign session: frames come from the helper pipe; the local
		// capture loop (and its encoder) never runs.
		var ctl frameCtl = foreignCtl{h: act.helper}
		act.enc.Store(&ctl)
		go func() {
			defer close(act.done)
			m.pumpForeign(ctx, act, pub)
		}()
		return
	}

	enc := capture.NewEncoder(m.cfg.Quality)
	enc.MaxWidth = m.cfg.MaxWidth
	enc.KeyframeInterval = 2 * m.cfg.FPS
	// Congestion probe for the fps ladder: pacing steps fps down while
	// the outbound queue is backing up, before quality steps down.
	enc.Congested = func() bool {
		out, limit := act.frameSink(defaultSink, m.cfg.BufferedAmountLimit)
		return out.BufferedAmount() > limit/2
	}
	var ctl frameCtl = enc
	act.enc.Store(&ctl) // keyframe requests target this stream's encoder
	// The overlay cursor: its normalized position rides along as a text
	// message whenever it moves (best-effort; browsers without support
	// ignore text frames). Frames are cursor-free, so the browser draws
	// the pointer from these messages — and echoes it locally while
	// controlling. The session's switchable source mirrors the live
	// delegate's cursor (no support reads as "no cursor").
	cs := act.sw
	pub.prepare = func() { enc.Tiles = act.tilesOK.Load() }
	pub.setQuality = func(q int) { enc.Quality = q }
	pub.commitTiles = enc.CommitTiles
	pub.cursor = func() (float64, float64, bool) {
		if cs == nil {
			return 0, 0, false
		}
		return cs.CursorPos()
	}
	pub.capEnc = func() (int, int) { return enc.LastCapMs, enc.LastEncMs }
	go func() {
		defer close(act.done)
		_ = capture.Loop(ctx, cs, m.cfg.FPS, enc, act.wake, pub.publish)
		m.log.Info("capture loop stopped", "from", act.peerID,
			"frames", pub.seq, "dropped", pub.dropped, "quality", pub.q)
	}()
}

// Adaptive quality (RustDesk-style, JPEG flavor): congestion or a busy
// send queue steps the quality down; an idle queue steps it back toward
// the configured level. The floor keeps text readable. Shared by the
// console capture loop and the foreign-session pump.
const (
	qFloor     = 30
	stepDown   = 10
	stepUp     = 5
	adaptEvery = 30 // ticks (~2 s at 15 fps)
	idleQueue  = 64 * 1024
)

// framePub carries the per-frame publish state shared by the console
// capture loop and the foreign-session pump: congestion drops, the
// quality ladder, cursor messages and the perf envelope are identical;
// only where policy lands and where stream metadata comes from differ
// (the hooks below).
type framePub struct {
	act   *activeSession
	sink  mediaSink
	limit uint64
	il    string // integrity label for the perf envelope
	qCfg  int    // configured quality ceiling for the ladder

	seq            uint32
	dropped        uint64
	q              int
	lastDropped    uint64
	ticks          int
	lastCX, lastCY float64
	winStart       time.Time
	winFrames      int
	winDrop        uint64

	// hooks: local sessions write the parent encoder; foreign sessions
	// forward policy down the pipe and read metadata from frame headers.
	prepare     func()                          // per-frame pre-publish (tile mode)
	setQuality  func(int)                       // quality ladder step landed
	commitTiles func()                          // tile-state commit (nil foreign)
	cursor      func() (float64, float64, bool) // cursor position now
	capEnc      func() (int, int)               // capture/encode ms of the last tick
}

// newFramePub binds the session-independent state; hooks attach per
// feed (local encoder or foreign pipe).
func (m *Manager) newFramePub(act *activeSession, defaultSink mediaSink) *framePub {
	return &framePub{
		act: act, sink: defaultSink,
		limit:  m.cfg.BufferedAmountLimit,
		il:     ilName(m.cfg.Integrity),
		qCfg:   m.cfg.Quality,
		q:      m.cfg.Quality,
		lastCX: -1, lastCY: -1,
		winStart: time.Now(),
	}
}

// publish handles one produced frame (nil jpeg = static tick: metadata
// messages only) exactly as the console loop always did.
func (p *framePub) publish(jpeg []byte) {
	act := p.act
	if p.prepare != nil {
		// Tile deltas activate once the controller announces support
		// (races are fine: the first Tiles encode without a baseline
		// ships a full frame, so the stream stays valid).
		p.prepare()
	}
	out, limit := act.frameSink(p.sink, p.limit)
	if out.BufferedAmount() > limit {
		p.dropped++
		return
	}
	p.ticks++
	if p.ticks%adaptEvery == 0 {
		switch {
		case p.dropped > p.lastDropped || out.BufferedAmount() > limit/4:
			if p.q > qFloor {
				p.q -= stepDown
			}
		case out.BufferedAmount() < idleQueue:
			if p.q < p.qCfg {
				p.q += stepUp
			}
		}
		p.lastDropped = p.dropped
		p.setQuality(p.q)
	}
	if cx, cy, cok := p.cursor(); cok && (cx != p.lastCX || cy != p.lastCY) {
		p.lastCX, p.lastCY = cx, cy
		cursor := `{"v":1,"type":"cursor","x":` +
			strconv.FormatFloat(cx, 'f', 4, 64) +
			`,"y":` + strconv.FormatFloat(cy, 'f', 4, 64)
		// Echo the newest input timestamp so the controller
		// measures the input round trip (stream HUD).
		if ts := act.lastTS.Load(); ts > 0 {
			cursor += `,"ts":` + strconv.FormatInt(ts, 10)
		}
		_ = p.sink.SendText(cursor + `}`)
	}
	// Perf envelope: ship the window's per-leg numbers every couple of
	// seconds. i2f rides as 0 (hidden client-side) unless an input was
	// injected within the window.
	p.winFrames++
	if elapsed := time.Since(p.winStart); elapsed >= 2*time.Second {
		i2f := 0
		if t := act.lastInject.Load(); t > 0 {
			if ms := time.Now().UnixMilli() - t; ms >= 0 && ms < 2_000 {
				i2f = int(ms)
			}
		}
		capMs, encMs := 0, 0
		if p.capEnc != nil {
			capMs, encMs = p.capEnc()
		}
		_ = p.sink.SendText(`{"v":1,"type":"perf","cap":` +
			strconv.Itoa(capMs) +
			`,"enc":` + strconv.Itoa(encMs) +
			`,"i2f":` + strconv.Itoa(i2f) +
			`,"fps":` + strconv.Itoa(p.winFrames*1000/int(elapsed.Milliseconds()+1)) +
			`,"drop":` + strconv.FormatUint(p.dropped-p.winDrop, 10) +
			`,"il":"` + p.il + `"}`)
		p.winStart, p.winFrames, p.winDrop = time.Now(), 0, p.dropped
	}
	if jpeg == nil {
		return // static screen; cursor update above was the payload
	}
	chunks, err := frames.Chunk(p.seq, jpeg)
	if err != nil {
		return
	}
	for _, c := range chunks {
		if err := out.Send(c); err != nil {
			return // frame lost mid-flight: no commit, tiles stay dirty
		}
	}
	if p.commitTiles != nil {
		p.commitTiles() // frame went out: apply the tile-state update
	}
	p.seq++
}

// pumpForeign streams one foreign session: start the helper's capture
// loop, pump its frames into the shared publish path, forward policy
// (quality ladder, tiles) and stream controls, and end the helper with
// the session (its lifetime is one view session — exit on EOF).
func (m *Manager) pumpForeign(ctx context.Context, act *activeSession, pub *framePub) {
	h := act.helper
	start := worker.StartMsg{
		Type:     "start",
		Display:  int(act.dispIdx.Load()),
		FPS:      m.cfg.FPS,
		Quality:  pub.q,
		MaxWidth: m.cfg.MaxWidth,
		Tiles:    act.tilesOK.Load(),
	}
	if err := h.Start(start); err != nil {
		m.log.Warn("helper start failed", "from", act.peerID, "err", err)
		h.Close()
		return
	}
	defer h.Close() // session over → helper exits (EOF)

	// Tile policy watcher: forward controller tile support when it
	// changes (the helper encodes deltas only when the parent says so).
	go func() {
		tiles := act.tilesOK.Load()
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
				if cur := act.tilesOK.Load(); cur != tiles {
					tiles = cur
					h.Policy(nil, &tiles)
				}
			}
		}
	}()

	// Metadata of the frame being published (from its header): the
	// hooks read what the pump last saw.
	var hdr worker.FrameHeader
	pub.cursor = func() (float64, float64, bool) {
		return hdr.CX, hdr.CY, hdr.CursorOK
	}
	pub.capEnc = func() (int, int) { return hdr.CapMs, hdr.EncMs }
	pub.setQuality = func(q int) { h.Policy(&q, nil) }

	pumpErr := make(chan error, 1)
	go func() {
		pumpErr <- h.Pump(func(jpeg []byte, fh worker.FrameHeader) {
			hdr = fh
			pub.publish(jpeg)
		}, func(cm worker.CtrlMsg) {
			m.helperCtrl(act, cm)
		})
	}()
	select {
	case err := <-pumpErr:
		if err != nil && ctx.Err() == nil {
			m.log.Warn("helper pump ended", "from", act.peerID, "err", err)
			// The helper died mid-stream: end the session asynchronously
			// (closeLocked waits for act.done, which closes only after
			// this function returns — never call it inline).
			go m.dropIfCurrent(act)
		}
	case <-ctx.Done():
		// Session teardown: close the pipe so Pump's read unblocks; the
		// helper sees EOF and exits.
		h.Close()
		if err := <-pumpErr; err != nil {
			m.log.Debug("helper pump drain", "from", act.peerID, "err", err)
		}
	}
}

// helperCtrl handles one control message from the helper: display
// switch echoes, input failures, early stream end.
func (m *Manager) helperCtrl(act *activeSession, cm worker.CtrlMsg) {
	switch cm.Type {
	case worker.MsgDisplayEcho:
		if geo := foreignGeo(act.helper, act.displays, cm.Display); geo != nil {
			act.geo.Store(geo)
		}
		act.dispIdx.Store(int64(cm.Display))
		_ = act.reply(signaling.TypeCtrl, signaling.CtrlPayload{
			Event: signaling.CtrlEventDisplay, Display: cm.Display,
		})
	case worker.MsgDisplayFail:
		m.log.Warn("foreign display switch denied", "from", act.peerID, "display", cm.Display, "err", cm.Err)
		_ = act.reply(signaling.TypeCtrl, signaling.CtrlPayload{
			Event:   signaling.CtrlEventDisplay,
			Reason:  "no-display",
			Display: cm.Display,
		})
	case worker.MsgInputFailed:
		act.bad.Add(1)
		m.log.Debug("helper input failed", "from", act.peerID, "err", cm.Err)
	case worker.MsgStopped:
		// The helper's stream ended early (capture died): end the view
		// session cleanly so the controller reconnects instead of
		// staring at a frozen frame. Async: this runs inside the pump
		// callback and closeLocked waits for act.done.
		m.log.Warn("helper stream ended", "from", act.peerID)
		go m.dropIfCurrent(act)
	default:
		m.log.Debug("helper control message", "type", cm.Type)
	}
}

// ilName renders a mandatory-label RID for the perf envelope: the
// controller warns when UIPI blocks input into elevated windows.
func ilName(rid uint32) string {
	switch {
	case rid >= 16384:
		return "system"
	case rid >= 12288:
		return "high"
	case rid >= 8192:
		return "medium"
	case rid > 0:
		return "low"
	default:
		return "unknown"
	}
}

// HandleRelay delivers one relay-transport envelope from the controller
// of the active relay session (ADR-010). Text carries input events and
// §5 action envelopes — byte-identical to or1 text frames on the p2p
// path. Inbound binary is reserved: v1 streams agent→controller only.
func (m *Manager) HandleRelay(from string, rp signaling.RelayPayload) {
	m.mu.Lock()
	act := m.active
	match := act != nil && act.peerID == from && act.relay.Reply != nil
	m.mu.Unlock()
	if !match {
		return
	}
	// Side-channel tunneling (ADR-010 amendment 3): Text carries the
	// channel's own JSON protocol verbatim when Ch is set.
	if rp.Ch != "" {
		m.handleChan(act, rp.Ch, []byte(rp.Text))
		return
	}
	if rp.Data != "" {
		// A v1 hub bridges a controller's binary chan frame into a
		// base64 envelope; the payload keeps its [chan tag][bytes] shape.
		if b, err := base64.StdEncoding.DecodeString(rp.Data); err == nil && len(b) >= 2 {
			m.handleChan(act, string(b[0:1]), b[1:])
		}
		return
	}
	if rp.Text != "" {
		m.handleInput(act, []byte(rp.Text))
	}
}

// HandleRelayBinary delivers one binary side-channel frame (protocol 2
// path): payload is [chan tag][bytes] — file chunks, terminal bytes.
func (m *Manager) HandleRelayBinary(from string, payload []byte) {
	m.mu.Lock()
	act := m.active
	match := act != nil && act.peerID == from && act.relay.Reply != nil
	m.mu.Unlock()
	if !match || len(payload) < 1 {
		return
	}
	m.handleChan(act, string(payload[0:1]), payload[1:])
}

// handleChan routes one side-channel message to its channel handler.
func (m *Manager) handleChan(act *activeSession, ch string, data []byte) {
	switch ch {
	case signaling.ChanFiles:
		if fs := act.files.Load(); fs != nil {
			fs.tunnel(data)
		}
	case signaling.ChanTerm:
		if ts := act.termSt.Load(); ts != nil {
			ts.tunnel(data)
		}
	case signaling.ChanAudio:
		if as := act.audioSt.Load(); as != nil {
			as.tunnel(data)
		}
	}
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
	// Keyframe request: a view-only controller may ask for one (loss
	// recovery, join mid-stream) — no input consent involved, and it is
	// not an input event, so it stays out of the audit counters.
	if kind, ok := peekKind(data); ok && kind == "keyframe" {
		if e := act.enc.Load(); e != nil {
			(*e).RequestKeyframe()
			act.noteKeyframeReq(*e)
		}
		return
	}
	// Capability announcement (tile deltas): like keyframe requests,
	// this is stream metadata, not input — accepted without consent
	// gating so a view-only controller can enable delta frames.
	if kind, ok := peekKind(data); ok && kind == "proto" {
		var req struct {
			Tiles int `json:"tiles"`
		}
		if err := json.Unmarshal(data, &req); err == nil && req.Tiles >= 1 {
			act.tilesOK.Store(true)
		}
		return
	}
	// Display switch (multi-monitor): a view-level stream control like
	// keyframe requests — what the operator watches changes, but nothing
	// on the host is touched, so no input consent is involved.
	if kind, ok := peekKind(data); ok && kind == "switch-display" {
		m.handleSwitchDisplay(act, data)
		return
	}
	// Clipboard sync (set/fetch): control-grade, like input injection —
	// pasting into the host mutates it, reading it exfiltrates it.
	if kind, ok := peekKind(data); ok && (kind == "clipboard" || kind == "clipboard-fetch") {
		m.handleClipboard(act, data)
		return
	}
	ev, err := input.ParseEvent(data)
	if err != nil {
		act.bad.Add(1)
		m.log.Debug("bad input event", "from", act.peerID, "err", err)
		return
	}
	// A parsed input event is deliberate controller activity — it resets
	// the idle-limit clock (ADR-013) even when the injection itself is
	// denied: the controller is at the keyboard either way.
	act.lastActivity.Store(time.Now().UnixNano())
	if !act.inputOK {
		act.bad.Add(1)
		m.log.Warn("input event denied (input control disabled)", "from", act.peerID, "kind", ev.Kind)
		return
	}
	act.events.Add(1)
	if ev.TS > 0 {
		act.lastTS.Store(ev.TS) // echoed in the next cursor envelope (HUD)
	}
	// Foreign session (session targeting): the RAW event forwards to the
	// helper — it parses and remaps against ITS session's geometry (the
	// parent's geo is the console's). No parent-side remap or inject.
	if act.helper != nil {
		if err := act.helper.InputRaw(data); err != nil {
			act.bad.Add(1)
			m.log.Debug("helper input forward failed", "from", act.peerID, "kind", ev.Kind, "err", err)
			return
		}
		act.lastInject.Store(time.Now().UnixMilli())
		act.wakeInput()
		return
	}
	// Mouse moves carry the shown display's fractions; remap them into
	// the virtual-desktop space the injector writes (identity on
	// single-display hosts — see dispGeo).
	if ev.Kind == input.KindMouseMove {
		if g := act.geo.Load(); g != nil {
			ev.X = clampUnit(remapToVirtual(ev.X, g.disp.Min.X, g.disp.Dx(), g.virt.Min.X, g.virt.Dx()))
			ev.Y = clampUnit(remapToVirtual(ev.Y, g.disp.Min.Y, g.disp.Dy(), g.virt.Min.Y, g.virt.Dy()))
		}
	}
	if err := m.cfg.Injector.Inject(ev); err != nil {
		act.bad.Add(1)
		m.log.Debug("inject failed", "from", act.peerID, "kind", ev.Kind, "err", err)
		return
	}
	act.lastInject.Store(time.Now().UnixMilli())
	// The host just changed under the injected input — capture now so
	// the controller sees the reaction instead of waiting out the idle
	// tick (the dominant latency share on slow-capture hosts).
	act.wakeInput()
}

// handleSwitchDisplay swaps the session's capture source to another
// display (multi-monitor roadmap item): the stream loop keeps running,
// the encoder is invalidated so the next frame is a full keyframe of
// the new display, and a "display" ctrl event tells the controller the
// authoritative state (echo on success, "no-display" on a stale
// selector). View-level, like keyframe requests — deliberate activity,
// but not input control and not audited as an action.
func (m *Manager) handleSwitchDisplay(act *activeSession, data []byte) {
	var req struct {
		Display int `json:"display"`
	}
	if err := json.Unmarshal(data, &req); err != nil {
		act.bad.Add(1)
		m.log.Debug("bad switch-display envelope", "from", act.peerID, "err", err)
		return
	}
	act.lastActivity.Store(time.Now().UnixNano()) // deliberate controller action (ADR-013)
	if req.Display == int(act.dispIdx.Load()) {
		// No-op switch: echo the authoritative state without touching
		// the source.
		_ = act.reply(signaling.TypeCtrl, signaling.CtrlPayload{
			Event: signaling.CtrlEventDisplay, Display: req.Display,
		})
		return
	}
	// Foreign session: validate against the helper's display snapshot
	// and forward the switch; the authoritative echo (geo/dispIdx update
	// + ctrl event) comes back through helperCtrl. Keyframe via foreignCtl.
	if act.helper != nil {
		found := false
		for _, d := range act.displays {
			if d.Index == req.Display {
				found = true
				break
			}
		}
		if !found {
			m.log.Warn("foreign display switch denied", "from", act.peerID, "display", req.Display)
			_ = act.reply(signaling.TypeCtrl, signaling.CtrlPayload{
				Event:   signaling.CtrlEventDisplay,
				Reason:  "no-display",
				Display: req.Display,
			})
			return
		}
		if err := act.helper.Switch(req.Display); err != nil {
			m.log.Warn("foreign switch forward failed", "from", act.peerID, "err", err)
			return
		}
		return
	}
	ch, err := pickDisplay(m.src, req.Display)
	if err != nil {
		m.log.Warn("display switch denied", "from", act.peerID, "display", req.Display, "err", err)
		_ = act.reply(signaling.TypeCtrl, signaling.CtrlPayload{
			Event:   signaling.CtrlEventDisplay,
			Reason:  "no-display",
			Display: req.Display,
		})
		return
	}
	if act.sw != nil {
		act.sw.set(ch.src)
	}
	if ch.geo != nil {
		act.geo.Store(ch.geo)
	}
	act.dispIdx.Store(int64(ch.idx))
	if e := act.enc.Load(); e != nil {
		(*e).Invalidate()      // new geometry: the tile baseline is stale now
		(*e).RequestKeyframe() // full frame of the new display as soon as possible
	}
	m.log.Info("display switched", "from", act.peerID, "display", ch.idx)
	act.wakeInput()
	_ = act.reply(signaling.TypeCtrl, signaling.CtrlPayload{
		Event: signaling.CtrlEventDisplay, Display: ch.idx,
	})
}

// Keyframe-burst detection windows: two or more requests inside
// lossWindow mean the controller keeps losing frames, so the encoder's
// wall-clock keyframe floor drops to capture's keyframeLossInterval for
// lossBoostFor — the next lost keyframe is followed by another one
// quickly instead of waiting out the regular 2 s floor per recovery.
const (
	lossWindow     = 10 * time.Second
	lossBurstAfter = 2
	lossBoostFor   = 10 * time.Second
)

// noteKeyframeReq records one controller keyframe request and flags a
// loss burst on the encoder when they pile up (roadmap: keyframe rate
// on loss). The request itself already shipped one keyframe; this makes
// the FOLLOWING losses recover without another round-trip.
func (act *activeSession) noteKeyframeReq(e frameCtl) {
	now := time.Now()
	cutoff := now.Add(-lossWindow)
	act.kfMu.Lock()
	kept := act.kfTimes[:0]
	for _, t := range act.kfTimes {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	kept = append(kept, now)
	act.kfTimes = kept
	burst := len(kept) >= lossBurstAfter
	act.kfMu.Unlock()
	if burst {
		e.LossBurst(lossBoostFor)
	}
}

// handleAction routes one §5 action envelope to the device executor and
// answers with its action-result on the same DataChannel. Actions are
// available inside the password-gated session without input consent: the
// executor owns its policy (allowlists, system dialogs).
func (m *Manager) handleAction(act *activeSession, data []byte) {
	act.actions.Add(1)
	act.lastActivity.Store(time.Now().UnixNano()) // deliberate controller action (ADR-013)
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

// handleClipboard serves one {"kind":"clipboard"} envelope: text set
// (controller paste) and fetch (host text back). Both directions are
// control-grade; replies ride the action-reply path (or1 text / relay
// text envelope). Audit: counted in actions, denials in bad.
func (m *Manager) handleClipboard(act *activeSession, data []byte) {
	act.actions.Add(1)
	act.lastActivity.Store(time.Now().UnixNano()) // deliberate controller action (ADR-013)
	if !act.inputOK {
		act.bad.Add(1)
		m.log.Warn("clipboard denied (input control disabled)", "from", act.peerID)
		m.replyAction(act, []byte(`{"v":1,"type":"clipboard-error","error":"input-control-disabled"}`))
		return
	}
	var req struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(data, &req); err != nil {
		act.bad.Add(1)
		m.replyAction(act, []byte(`{"v":1,"type":"clipboard-error","error":"bad-envelope"}`))
		return
	}
	// Set form carries a text field; the fetch form does not.
	if req.Text != nil {
		if len(*req.Text) > maxClipboardBytes {
			act.bad.Add(1)
			m.replyAction(act, []byte(`{"v":1,"type":"clipboard-error","error":"text-too-large"}`))
			return
		}
		if m.cfg.Clipboard == nil {
			m.replyAction(act, []byte(`{"v":1,"type":"clipboard-error","error":"clipboard-unsupported"}`))
			return
		}
		if err := m.cfg.Clipboard.WriteText(*req.Text); err != nil {
			m.log.Warn("clipboard write failed", "from", act.peerID, "err", err)
			m.replyAction(act, []byte(`{"v":1,"type":"clipboard-error","error":"`+err.Error()+`"}`))
			return
		}
		m.log.Info("clipboard set from controller", "from", act.peerID, "bytes", len(*req.Text))
		act.wakeInput() // pasted text often triggers host UI changes
		return
	}
	// Fetch: send the host text back.
	if m.cfg.Clipboard == nil {
		m.replyAction(act, []byte(`{"v":1,"type":"clipboard-error","error":"clipboard-unsupported"}`))
		return
	}
	text, err := m.cfg.Clipboard.ReadText()
	if err != nil {
		m.log.Warn("clipboard read failed", "from", act.peerID, "err", err)
		m.replyAction(act, []byte(`{"v":1,"type":"clipboard-error","error":"`+err.Error()+`"}`))
		return
	}
	if len(text) > maxClipboardBytes {
		text = text[:maxClipboardBytes] // single-envelope cap; truncated
	}
	payload, err := json.Marshal(&struct {
		V    int    `json:"v"`
		Type string `json:"type"`
		Text string `json:"text"`
	}{1, "clipboard", text})
	if err != nil {
		return
	}
	m.replyAction(act, payload)
}

// maxClipboardBytes bounds clipboard text in one envelope (the hub caps
// envelopes at 1 MiB; stay clear of it).
const maxClipboardBytes = 512 * 1024

// replyAction writes one action-result text frame back to the controller:
// or1 on the p2p path, a relay envelope on the relay path (ADR-010).
func (m *Manager) replyAction(act *activeSession, result []byte) {
	if len(result) == 0 {
		return
	}
	if act.relay.Reply != nil {
		sink := relaySink{act.relay, &act.relayBytes}
		if err := sink.SendText(string(result)); err != nil {
			m.log.Debug("action relay reply failed", "from", act.peerID, "err", err)
		}
		return
	}
	m.mu.Lock()
	dc := act.dc
	m.mu.Unlock()
	if dc == nil {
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

// limitWatch ends the session when it breaches its lifetime limits
// (ADR-013): MaxSessionDur caps the wall-clock span; IdleTimeout caps the
// span without deliberate controller activity (input events, actions,
// clipboard — a passive viewer is idle by definition). The controller
// gets one "session-ended" ctrl event with the reason before teardown.
// The watcher exits as soon as the session is no longer the active one.
func (m *Manager) limitWatch(act *activeSession) {
	if m.cfg.MaxSessionDur <= 0 && m.cfg.IdleTimeout <= 0 {
		return // limits off (the default)
	}
	tick := m.cfg.LimitTick
	if tick <= 0 {
		tick = 15 * time.Second
	}
	go func() {
		t := time.NewTicker(tick)
		defer t.Stop()
		for range t.C {
			m.mu.Lock()
			if m.active != act {
				m.mu.Unlock()
				return
			}
			reason := ""
			switch {
			case m.cfg.MaxSessionDur > 0 && time.Since(act.startedAt) >= m.cfg.MaxSessionDur:
				reason = "max-duration"
			case m.cfg.IdleTimeout > 0 && time.Since(time.Unix(0, act.lastActivity.Load())) >= m.cfg.IdleTimeout:
				reason = "idle"
			}
			if reason == "" {
				m.mu.Unlock()
				continue
			}
			m.log.Info("session limit reached; ending session", "from", act.peerID, "reason", reason)
			m.mu.Unlock()
			// Notify first (outside the lock), then tear down.
			_ = act.reply(signaling.TypeCtrl, signaling.CtrlPayload{
				Event:  signaling.CtrlEventSessionEnded,
				Reason: reason,
			})
			m.mu.Lock()
			if m.active == act {
				m.closeLocked("session limit: " + reason)
			}
			m.mu.Unlock()
			return
		}
	}()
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

// dropIfCurrent ends the session only if it is still the active one.
// Stale teardown callbacks from a replaced session (ICE closed, data
// channel closed) fire after its successor is installed — and a relay
// session succeeds a p2p attempt with the SAME peer id (ADR-010) — so
// matching by id alone would kill the new session.
func (m *Manager) dropIfCurrent(act *activeSession) {
	m.mu.Lock()
	if m.active == act {
		m.closeLocked("peer ended session")
	}
	m.mu.Unlock()
}

// ActivePeer returns the peer id of the current session, if any (used by
// tests and status surfaces).
func (m *Manager) ActivePeer() (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		return "", false
	}
	return m.active.peerID, true
}

// KickActive ends the current session at the admin's request (ctrl
// event kick-session): the controller gets the same session-ended
// notice the lifetime limits use, then the session tears down. The
// agent stays connected. Reports whether there was a session to end.
func (m *Manager) KickActive(reason string) bool {
	m.mu.Lock()
	act := m.active
	m.mu.Unlock()
	if act == nil {
		return false
	}
	// Notify first (outside the lock), then tear down — the same shape
	// the lifetime-limit watcher uses.
	_ = act.reply(signaling.TypeCtrl, signaling.CtrlPayload{
		Event:  signaling.CtrlEventSessionEnded,
		Reason: reason,
	})
	m.mu.Lock()
	if m.active == act {
		m.closeLocked("admin kick: " + reason)
	}
	m.mu.Unlock()
	return true
}

// HandlePeerOffline ends the active relay session when a unicast envelope
// to its controller bounced (ADR-010). Relay writes succeed all the way
// to the hub even after the controller vanishes — the async peer-offline
// error is the only liveness signal — and a stale error for an old peer
// id must not kill a successor session, hence the id check.
func (m *Manager) HandlePeerOffline(peerID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil || m.active.relay.Reply == nil || m.active.peerID != peerID {
		return
	}
	m.log.Info("relay controller gone (peer-offline); ending session", "from", peerID)
	m.closeLocked("relay peer offline")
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
	// Foreign session: the pump closed the helper on exit; when the
	// stream never started (ICE never opened), close it here — its
	// lifetime is the view session either way.
	if act.helper != nil {
		act.helper.Close()
	}
	m.log.Info("session closed",
		"from", act.peerID, "reason", reason,
		"input_events", act.events.Load(), "input_bad", act.bad.Load(),
		"actions", act.actions.Load(), "transfers", act.transfers.Load(),
		"term_sessions", act.terms.Load(), "audio_sessions", act.audios.Load(),
		"offers_rate_limited_total", m.rateLimited.Load())
	// Session audit (ADR-008 follow-up): hand the finished session to
	// the sink, which sends one "report" envelope hub-ward when the hub
	// advertised the capability. Async: a slow socket must not hold mu,
	// and a lost report (dead connection) only under-reports the audit.
	m.reportSession(act)
	// Relay sessions have no peer connection to close (ADR-010); the
	// capture loop is already stopped above via cancel. Their side
	// channels (files / term / audio tunnel) have no OnClose either —
	// clean up here.
	if act.relay.Reply != nil {
		if fs := act.files.Load(); fs != nil {
			fs.cleanup()
		}
		if ts := act.termSt.Load(); ts != nil {
			ts.cleanup()
		}
		if as := act.audioSt.Load(); as != nil {
			as.cleanup()
		}
	}
	if act.pc != nil {
		go func(pc *webrtc.PeerConnection) {
			_ = pc.Close()
		}(act.pc)
	}
}

// reportSession snapshots one finished session and delivers it to the
// audit sink off the manager lock. No sink, no device id, or no start
// stamp (tests, mobile host, pre-config agents) → nothing is sent.
func (m *Manager) reportSession(act *activeSession) {
	if m.cfg.DeviceID == "" || act.startedAt.IsZero() {
		return
	}
	m.reportMu.Lock()
	sink := m.reportSink
	m.reportMu.Unlock()
	if sink == nil {
		return
	}
	ended := time.Now()
	rep := SessionReport{
		Kind:        signaling.ReportKind,
		Device:      m.cfg.DeviceID,
		Controller:  act.peerID,
		Transport:   act.transport,
		StartedAt:   act.startedAt.Unix(),
		EndedAt:     ended.Unix(),
		DurationMS:  ended.Sub(act.startedAt).Milliseconds(),
		InputEvents: act.events.Load(),
		InputBad:    act.bad.Load(),
		Actions:     act.actions.Load(),
		Transfers:   act.transfers.Load(),
		Terms:       act.terms.Load(),
		Audios:      act.audios.Load(),
	}
	if act.relay.Reply != nil {
		rep.BytesTX = act.relayBytes.Load()
	} else {
		rep.BytesTX = -1 // p2p media bypasses us; unknown
	}
	go func() {
		if err := sink(rep); err != nil {
			m.log.Debug("session report not delivered", "controller", rep.Controller, "err", err)
		}
	}()
}
