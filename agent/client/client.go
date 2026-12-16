// Package client maintains the agent's signaling session: connect, register,
// serve inbound envelopes, reconnect with exponential backoff and jitter.
package client

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"openrelay/agent/identity"
	"openrelay/agent/session"
	"openrelay/internal/signaling"
)

// Dialer abstracts how the client obtains a signaling connection; tests
// substitute in-memory implementations.
type Dialer interface {
	Dial(ctx context.Context, url string) (signaling.Conn, error)
}

// WSDialer dials ws:// or wss:// signaling endpoints.
type WSDialer struct{}

// Dial connects to the given signaling URL.
func (WSDialer) Dial(ctx context.Context, url string) (signaling.Conn, error) {
	d := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	c, _, err := d.DialContext(ctx, url, nil)
	if err != nil {
		return nil, err
	}
	return signaling.NewWSConn(c), nil
}

// Options configures a Client.
type Options struct {
	ServerURL string
	Identity  *identity.Identity
	Platform  string
	// Mode is the device mode advertised in hello (ADR-004): "managed" or
	// "assisted". Empty = assisted.
	Mode string
	// WoLMAC is the primary interface MAC (12 hex) advertised in hello so
	// the admin plane can Wake-on-LAN the device. Empty = not advertised.
	WoLMAC string
	// Logins lists the host's interactive login sessions (session
	// targeting) advertised in hello; nil on non-Windows hosts. A
	// snapshot: refreshed on every reconnect of this client.
	Logins []signaling.LoginSession
	Log    *slog.Logger
	Dialer Dialer
	// Manager runs view sessions (M1). When nil, media signaling is logged
	// and ignored (used by older tests).
	Manager *session.Manager
	// Preview, when set, captures one small primary-display JPEG for
	// device-list thumbnail requests (hub-consumed "preview" envelopes).
	// Nil disables the feature (privacy): requests answer with an error.
	Preview func() ([]byte, error)
	// InitialBackoff and MaxBackoff shape the reconnect curve; zero values
	// select the defaults (1 s, 30 s).
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
}

// Client is the agent-side signaling session manager.
type Client struct {
	opts Options
	log  *slog.Logger
	// previewMu serializes thumbnail captures and lastPreview rate-
	// limits them (device-list previews): the admin polls while the
	// list is open, but nothing here may turn the agent into a
	// background capture pump.
	previewMu   sync.Mutex
	lastPreview time.Time
	// relayBinary is set when the hub negotiated protocol 2 for this
	// connection (welcome Proto): relay media then goes out as raw
	// binary frames instead of base64 JSON envelopes. Reset per session.
	relayBinary bool
	// reports mirrors the welcome "reports" capability of the CURRENT
	// connection: session-audit envelopes are only sent to hubs that
	// announced them (an unknown type would end an old hub's connection).
	reports bool
}

// New builds a client, filling in defaults for nil fields.
func New(opts Options) *Client {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	if opts.Dialer == nil {
		opts.Dialer = WSDialer{}
	}
	if opts.InitialBackoff <= 0 {
		opts.InitialBackoff = time.Second
	}
	if opts.MaxBackoff <= 0 {
		opts.MaxBackoff = 30 * time.Second
	}
	return &Client{opts: opts, log: opts.Log}
}

// lockedSender serializes envelope writes on one connection: signaling
// writes come from the reader loop and from pion callbacks concurrently,
// and the underlying WebSocket does not allow concurrent writers.
type lockedSender struct {
	conn signaling.Conn
	mu   sync.Mutex
	// relayBinary mirrors the client's negotiated flag at sender build
	// time: binary relay media is offered to the session manager only
	// when the hub speaks protocol 2.
	relayBinary bool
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

// replyBinary builds the binary media sender bound to one peer: raw
// relay frames with no JSON or base64 on the path (protocol 2). nil
// when the hub predates binary framing — callers fall back to JSON.
func (s *lockedSender) replyBinary(to string) func([]byte) error {
	if !s.relayBinary {
		return nil
	}
	return func(data []byte) error {
		frame, err := signaling.EncodeBinaryRelay(to, data)
		if err != nil {
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.conn.WriteBinary(frame)
	}
}

// replyChan builds the side-channel sender bound to one peer (ADR-010
// amendment 3): chan-flagged relay frames through the same binary path.
// nil without protocol 2 — the session falls back to chan-tagged JSON
// envelopes.
func (s *lockedSender) replyChan(to string) func(ch string, data []byte) error {
	if !s.relayBinary {
		return nil
	}
	return func(ch string, data []byte) error {
		frame, err := signaling.EncodeChanRelay(to, ch, data)
		if err != nil {
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.conn.WriteBinary(frame)
	}
}

// Run keeps a session alive until ctx is cancelled, reconnecting with
// exponential backoff and ±20% jitter. It returns nil on ctx cancellation.
func (c *Client) Run(ctx context.Context) error {
	backoff := c.opts.InitialBackoff
	for {
		err := c.session(ctx)
		if c.opts.Manager != nil {
			c.opts.Manager.CloseAll()
		}
		if ctx.Err() != nil {
			return nil
		}
		c.log.Warn("signaling session ended; reconnecting", "err", err, "backoff", backoff.String())
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(jitter(backoff)):
		}
		backoff *= 2
		if backoff > c.opts.MaxBackoff {
			backoff = c.opts.MaxBackoff
		}
	}
}

// session performs one connect → hello → welcome → serve cycle.
func (c *Client) session(ctx context.Context) error {
	conn, err := c.opts.Dialer.Dial(ctx, c.opts.ServerURL)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer func() { _ = conn.Close() }()

	pubKey, err := c.opts.Identity.PublicKeyBase64()
	if err != nil {
		return fmt.Errorf("pubkey: %w", err)
	}
	hello := &signaling.Envelope{
		V:    signaling.ProtoVersion,
		Type: signaling.TypeHello,
		Payload: signaling.MustPayload(signaling.HelloPayload{
			Role:     signaling.RoleHost,
			DeviceID: c.opts.Identity.DeviceID,
			Name:     c.opts.Identity.Name,
			Platform: c.opts.Platform,
			Mode:     c.opts.Mode,
			PubKey:   pubKey,
			Proto:    signaling.ProtoVersion,
			WoLMAC:   c.opts.WoLMAC,
			Sessions: c.opts.Logins,
		}),
	}
	if err := conn.WriteEnvelope(hello); err != nil {
		return fmt.Errorf("send hello: %w", err)
	}

	envCh, binCh, errCh := startReader(conn)
	sender := &lockedSender{conn: conn, relayBinary: c.relayBinary}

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
			// Binary relay frames need the hub on protocol 2; the
			// welcome echoes the negotiated version. The sender was
			// built before the welcome, so refresh its flag too.
			c.relayBinary = wp.Proto >= 2
			sender.relayBinary = c.relayBinary
			// Session-audit capability (ADR-008 follow-up): only hubs
			// that announced "reports" get report envelopes. The sink
			// is refreshed per connection — the Manager outlives them.
			c.reports = wp.Reports
			if c.opts.Manager != nil {
				c.opts.Manager.SetReportSink(c.sessionReportSink(sender))
			}
			// Device authentication (ADR-005): sign the challenge.
			if wp.Challenge != "" {
				msg := signaling.AuthMessage(wp.DeviceID, wp.Challenge)
				sig, err := c.opts.Identity.Sign(msg)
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
				c.log.Info("device authenticated (challenge signed)")
			}
			c.log.Info("registered with server", "server", wp.Server, "device", wp.DeviceID)
		case signaling.TypeError:
			return helloError(env)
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
			c.handle(sender, env)
		case frame := <-binCh:
			// Chan-tunnel binary (ADR-010 amendment 3): rewrite the
			// header into [sender id][chan tag][bytes] for the manager.
			if c.opts.Manager != nil {
				c.opts.Manager.HandleRelayBinary(
					hex.EncodeToString(frame[2:signaling.BinaryRelayHeader]),
					frame[signaling.BinaryRelayHeader:])
			}
		}
	}
}

func helloError(env *signaling.Envelope) error {
	var ep signaling.ErrorPayload
	if err := signaling.DecodePayload(env, &ep); err != nil {
		return fmt.Errorf("server rejected hello")
	}
	return fmt.Errorf("server rejected hello: %s %s", ep.Code, ep.Message)
}

// Preview capture errors (device-list thumbnails).
var (
	errPreviewDisabled    = errors.New("previews disabled on this host")
	errPreviewRateLimited = errors.New("preview rate limited")
)

// makePreview captures one thumbnail, serialized and rate-limited: the
// admin polls while the list is open, but nothing here may turn the
// agent into a background capture pump. Preview == nil in the options
// disables the feature outright (privacy).
func (c *Client) makePreview() ([]byte, error) {
	if c.opts.Preview == nil {
		return nil, errPreviewDisabled
	}
	c.previewMu.Lock()
	defer c.previewMu.Unlock()
	if time.Since(c.lastPreview) < time.Second {
		return nil, errPreviewRateLimited
	}
	data, err := c.opts.Preview()
	if err != nil {
		return nil, err
	}
	c.lastPreview = time.Now()
	return data, nil
}

// sessionReportSink binds one connection's sender into the Manager's
// audit hook: finished sessions go out as "report" envelopes on that
// connection, silently skipped when the hub did not announce the
// capability (or the write fails — best-effort audit).
func (c *Client) sessionReportSink(sender *lockedSender) func(session.SessionReport) error {
	return func(rep session.SessionReport) error {
		if !c.reports {
			return nil
		}
		return sender.send(&signaling.Envelope{
			V:       signaling.ProtoVersion,
			Type:    signaling.TypeReport,
			Payload: signaling.MustPayload(rep),
		})
	}
}

// handle processes one post-welcome envelope.
func (c *Client) handle(sender *lockedSender, env *signaling.Envelope) {
	switch env.Type {
	case signaling.TypeOffer:
		if c.opts.Manager == nil {
			c.log.Info("offer ignored (no session manager)", "from", env.From)
			return
		}
		var op signaling.OfferPayload
		if err := signaling.DecodePayload(env, &op); err != nil {
			c.log.Warn("bad offer payload", "from", env.From, "err", err)
			return
		}
		c.opts.Manager.HandleOffer(env.From, op, session.Sender{
			Reply:       sender.reply(env.From),
			ReplyBinary: sender.replyBinary(env.From),
			ReplyChan:   sender.replyChan(env.From),
		})
	case signaling.TypeICE:
		if c.opts.Manager == nil {
			return
		}
		var ip signaling.ICESignalPayload
		if err := signaling.DecodePayload(env, &ip); err != nil {
			c.log.Debug("bad ice payload", "from", env.From, "err", err)
			return
		}
		c.opts.Manager.HandleICE(env.From, ip)
	case signaling.TypeBye:
		if c.opts.Manager != nil {
			c.opts.Manager.Drop(env.From)
		}
		c.log.Info("peer ended session", "from", env.From)
	case signaling.TypeRelay:
		if c.opts.Manager == nil {
			return
		}
		var rp signaling.RelayPayload
		if err := signaling.DecodePayload(env, &rp); err != nil {
			c.log.Debug("bad relay payload", "from", env.From, "err", err)
			return
		}
		c.opts.Manager.HandleRelay(env.From, rp)
	case signaling.TypeCtrl:
		// Admin-plane control (ADR-008 flow): the only ctrl event
		// addressed to the agent itself is kick-session — end the active
		// view session, stay connected. Controller-bound ctrl (relay
		// path) never lands here: relay payloads ride TypeRelay.
		var cp signaling.CtrlPayload
		if err := signaling.DecodePayload(env, &cp); err != nil {
			c.log.Debug("bad ctrl payload", "from", env.From, "err", err)
			return
		}
		if cp.Event != signaling.CtrlEventKickSession || c.opts.Manager == nil {
			return
		}
		reason := cp.Reason
		if reason == "" {
			reason = "kicked by admin"
		}
		if c.opts.Manager.KickActive(reason) {
			c.log.Warn("session kicked by admin", "reason", reason)
		}
	case signaling.TypePreview:
		// Device-list thumbnail (admin plane, hub-consumed): capture a
		// tiny JPEG and reference the request id in "to". Serialized and
		// rate-limited client-side — the hub allows one in flight per
		// device anyway, but a misbehaving hub must not turn the agent
		// into a capture pump.
		pp := signaling.PreviewPayload{}
		if data, err := c.makePreview(); err != nil {
			pp.Error = err.Error()
			c.log.Debug("preview capture failed", "err", err)
		} else {
			pp.Data = base64.StdEncoding.EncodeToString(data)
		}
		_ = sender.send(&signaling.Envelope{
			V:       signaling.ProtoVersion,
			Type:    signaling.TypePreview,
			To:      env.ID,
			Payload: signaling.MustPayload(pp),
		})
	case signaling.TypeAnswer:
		c.log.Info("ctrl received", "from", env.From, "type", env.Type, "payload", string(env.Payload))
	case signaling.TypeError:
		var ep signaling.ErrorPayload
		if err := signaling.DecodePayload(env, &ep); err != nil {
			c.log.Warn("undecodable error envelope", "err", err)
			return
		}
		c.log.Warn("server error", "code", ep.Code, "message", ep.Message)
		if ep.Code == signaling.CodePeerOffline && ep.To != "" && c.opts.Manager != nil {
			// A unicast envelope never reached its peer: for a relay
			// session (ADR-010) that means the controller is gone — the
			// writes themselves still succeed through the hub, so this
			// async error is the only liveness signal. Without it the
			// capture loop would stream into a dead peer forever.
			c.opts.Manager.HandlePeerOffline(ep.To)
		}
	default:
		c.log.Warn("unknown message type", "type", env.Type)
	}
}

func startReader(conn signaling.Conn) (
	<-chan *signaling.Envelope,
	<-chan []byte, // binary frames: chan-tunnel candidates (flags=1)
	<-chan error,
) {
	envCh := make(chan *signaling.Envelope, 32)
	binCh := make(chan []byte, 32)
	errCh := make(chan error, 1)
	go func() {
		for {
			msg, err := conn.Read()
			if err != nil {
				errCh <- err
				return
			}
			if msg.Binary {
				// Inbound binary relay frame. Media itself is
				// agent → controller only (ADR-010); what CAN arrive
				// controller → agent is the side-channel tunnel
				// (amendment 3): flags=1, payload [chan tag][bytes].
				// Anything else (legacy flags=0 media from a confused
				// peer) is dropped — never let a frame kill the
				// connection.
				if len(msg.Data) >= signaling.BinaryRelayHeader+1 &&
					msg.Data[0] == signaling.BinaryRelayVersion && msg.Data[1] == signaling.ChanFlag {
					binCh <- msg.Data
				}
				continue
			}
			envCh <- msg.Env
		}
	}()
	return envCh, binCh, errCh
}

// jitter returns d with ±20% random variation to avoid reconnect stampedes.
func jitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
}
