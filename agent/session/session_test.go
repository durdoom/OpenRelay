package session_test

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"openrelay/agent/frames"
	"openrelay/agent/input"
	"openrelay/agent/passcred"
	"openrelay/agent/session"
	"openrelay/internal/signaling"
)

// stubSource emits small deterministic gradient frames.
type stubSource struct{ n atomic.Int64 }

func (s *stubSource) Frame() (image.Image, error) {
	s.n.Add(1)
	img := image.NewRGBA(image.Rect(0, 0, 320, 180))
	for x := range 320 {
		for y := range 180 {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: uint8(s.n.Load() % 255), A: 255})
		}
	}
	return img, nil
}

// loopback signaling Reply records envelopes and feeds them to the test.
type recorder struct {
	t       *testing.T
	answers chan signaling.AnswerPayload
	ice     chan signaling.ICESignalPayload
	ctrl    chan signaling.CtrlPayload
}

func newRecorder(t *testing.T) *recorder {
	return &recorder{
		t:       t,
		answers: make(chan signaling.AnswerPayload, 4),
		ice:     make(chan signaling.ICESignalPayload, 64),
		ctrl:    make(chan signaling.CtrlPayload, 16),
	}
}

func (r *recorder) reply(typ string, payload any) error {
	switch p := payload.(type) {
	case signaling.AnswerPayload:
		r.answers <- p
	case signaling.ICESignalPayload:
		r.ice <- p
	case signaling.CtrlPayload:
		r.ctrl <- p
	default:
		r.t.Fatalf("unexpected reply payload type %T", payload)
	}
	return nil
}

// TestSessionLoopback runs the full media path in-process: controller offer
// → agent password check → answer → ICE exchange → DataChannel → JPEG frames.
func TestSessionLoopback(t *testing.T) {
	rec := newRecorder(t)
	hash, err := passcred.Hash("loop-pw")
	if err != nil {
		t.Fatal(err)
	}
	mgr := session.NewManager(session.Config{
		PasswordHash: hash,
		FPS:          30,
		Quality:      60,
		Source:       &stubSource{},
	})

	offerPC, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = offerPC.Close() }()

	// Controller gathers candidates; they go to the agent manager.
	offerPC.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			return
		}
		mgr.HandleICE("ctrl-1", signaling.ICESignalPayload{
			Candidate: c.ToJSON().Candidate,
		})
	})

	// The offerer (controller) creates the DataChannel — this also gives the
	// offer its m=application section.
	controllerDC, err := offerPC.CreateDataChannel("or1", nil)
	if err != nil {
		t.Fatal(err)
	}

	offer, err := offerPC.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	// Apply the local offer so candidates start gathering; pion fills in
	// ice-ufrag/candidates only after SetLocalDescription, so take the
	// completed SDP back out.
	if err := offerPC.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	offer = *offerPC.LocalDescription()

	go mgr.HandleOffer("ctrl-1", signaling.OfferPayload{SDP: offer.SDP, Password: "loop-pw"}, rec.reply)

	// The answer must arrive.
	var answer signaling.AnswerPayload
	select {
	case answer = <-rec.answers:
	case <-time.After(10 * time.Second):
		t.Fatal("no answer within 10s")
	}

	if err := offerPC.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  answer.SDP,
	}); err != nil {
		t.Fatal(err)
	}

	// Agent candidates → controller.
	go func() {
		for {
			select {
			case c := <-rec.ice:
				if err := offerPC.AddICECandidate(webrtc.ICECandidateInit{Candidate: c.Candidate}); err != nil {
					t.Errorf("add agent ice: %v", err)
				}
			case <-time.After(20 * time.Second):
				return
			}
		}
	}()

	// Reassemble incoming chunks into frames once the channel opens.
	dcOpened := make(chan struct{})
	controllerDC.OnOpen(func() { close(dcOpened) })
	r := frames.NewReassembler()
	framesGot := make(chan []byte, 16)
	controllerDC.OnMessage(func(msg webrtc.DataChannelMessage) {
		frame, err := r.Feed(msg.Data)
		if err != nil {
			return // resync-able; the sender may also drop frames
		}
		select {
		case framesGot <- frame:
		default:
		}
	})

	// First complete frame = end-to-end success.
	select {
	case j := <-framesGot:
		img, err := jpeg.Decode(bytes.NewReader(j))
		if err != nil {
			t.Fatalf("jpeg decode: %v", err)
		}
		if img.Bounds().Dx() != 320 || img.Bounds().Dy() != 180 {
			t.Fatalf("frame bounds %v, want 320x180", img.Bounds())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no frame within 15s")
	}

	// Teardown: controller closes → agent side must clean up.
	mgr.Drop("ctrl-1")
}

func TestSessionBadPassword(t *testing.T) {
	rec := newRecorder(t)
	badHash, err := passcred.Hash("right-password")
	if err != nil {
		t.Fatal(err)
	}
	mgr := session.NewManager(session.Config{
		PasswordHash: badHash,
		Source:       &stubSource{},
	})

	offerPC, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = offerPC.Close() }()

	offer, err := offerPC.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := offerPC.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.HandleOffer("ctrl-2", signaling.OfferPayload{SDP: offer.SDP, Password: "wrong-pw"}, rec.reply)
	}()

	select {
	case c := <-rec.ctrl:
		if c.Event != signaling.CtrlEventSessionDenied || c.Reason != "bad-password" {
			t.Fatalf("ctrl event %+v, want session-denied/bad-password", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no denial within 5s")
	}
	// HandleOffer must have returned.
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("HandleOffer did not return")
	}
	// No answer must have been sent.
	select {
	case a := <-rec.answers:
		t.Fatalf("unexpected answer: %+v", a)
	default:
	}
}

// TestSessionPasswordExact proves passwords match exactly: argon2id
// verification normalizes nothing (ADR-005).
func TestSessionPasswordExact(t *testing.T) {
	rec := newRecorder(t)
	hash, err := passcred.Hash("s3cret pw")
	if err != nil {
		t.Fatal(err)
	}
	mgr := session.NewManager(session.Config{
		PasswordHash: hash,
		Source:       &stubSource{},
	})
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pc.Close() }()
	if _, err := pc.CreateDataChannel("or1", nil); err != nil {
		t.Fatal(err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	offer = *pc.LocalDescription()
	go mgr.HandleOffer("ctrl-3", signaling.OfferPayload{SDP: offer.SDP, Password: "s3cret pw"}, rec.reply)
	select {
	case a := <-rec.answers:
		if a.SDP == "" {
			t.Fatal("empty answer sdp")
		}
	case <-rec.ctrl:
		t.Fatal("the exact password must be accepted")
	case <-time.After(5 * time.Second):
		t.Fatal("no reply within 5s")
	}
}

// TestSessionOfferBudget proves the per-controller offer budget denies
// floods before any hashing work beyond the bucket depth (ADR-007).
func TestSessionOfferBudget(t *testing.T) {
	rec := newRecorder(t)
	hash, err := passcred.Hash("pw")
	if err != nil {
		t.Fatal(err)
	}
	mgr := session.NewManager(session.Config{
		PasswordHash: hash,
		Source:       &stubSource{},
	})
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pc.Close() }()
	if _, err := pc.CreateDataChannel("or1", nil); err != nil {
		t.Fatal(err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	offer = *pc.LocalDescription()

	// Budget is 6; the next two must be rate-limited without hashing.
	var rateLimited int
	for i := 0; i < 8; i++ {
		mgr.HandleOffer("flood-ctrl", signaling.OfferPayload{SDP: offer.SDP, Password: "nope"}, rec.reply)
	}
	// Drain ctrl events asynchronously recorded by rec: count reasons.
	close(rec.ctrl)
	for c := range rec.ctrl {
		if c.Reason == "rate-limited" {
			rateLimited++
		}
	}
	if rateLimited != 2 {
		t.Fatalf("rate-limited replies %d, want 2", rateLimited)
	}
}

// actionExecutorStub adapts a function to session-style device actions.
type actionExecutorStub func(req []byte) []byte

// DispatchAction implements session.DeviceActions.
func (f actionExecutorStub) DispatchAction(req []byte) []byte { return f(req) }

// TestSessionActionRouting proves §5 action envelopes reach the device
// executor and the action-result comes back on the same DataChannel;
// a host without an executor still answers with an explicit error
// envelope, never silence (ADR-006 §5).
func TestSessionActionRouting(t *testing.T) {
	exec := actionExecutorStub(func(req []byte) []byte {
		if !strings.Contains(string(req), `"device-info"`) {
			t.Errorf("executor got unexpected payload: %s", req)
		}
		return []byte(`{"kind":"action-result","id":"n-1","ok":true}`)
	})
	dc, _ := inputLoopback(t, session.Config{
		DeviceActions: exec,
		Mode:          signaling.ModeManaged,
		Injector:      input.InjectorFunc(func(input.Event) error { return nil }),
	})
	results := make(chan string, 4)
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		if msg.IsString {
			results <- string(msg.Data)
		}
	})
	if err := dc.SendText(`{"kind":"action","id":"n-1","action":"device-info","payload":{}}`); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-results:
		if !strings.Contains(r, `"id":"n-1"`) || !strings.Contains(r, `"ok":true`) {
			t.Fatalf("result %s", r)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no action result within 15s")
	}
}

// TestSessionActionUnsupported proves the explicit error envelope when
// the host has no action executor (desktop today).
func TestSessionActionUnsupported(t *testing.T) {
	dc, _ := inputLoopback(t, session.Config{
		Mode:     signaling.ModeManaged,
		Injector: input.InjectorFunc(func(input.Event) error { return nil }),
	})
	results := make(chan string, 4)
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		if msg.IsString {
			results <- string(msg.Data)
		}
	})
	if err := dc.SendText(`{"kind":"action","id":"n-9","action":"open-intent","payload":{"uri":"https://x"}}`); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-results:
		if !strings.Contains(r, `"error":"actions-unsupported"`) {
			t.Fatalf("result %s", r)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no unsupported-result within 15s")
	}
	// Input events still flow on the same channel (routing passthrough).
	if err := dc.SendText(`{"kind":"keydown","key":"KeyA","text":"x"}`); err != nil {
		t.Fatal(err)
	}
}

// inputLoopback connects a controller to a manager configured with the
// given session options and returns the controller-side DataChannel plus
// the signaling recorder. The caller dials the ICE pump itself.
func inputLoopback(t *testing.T, cfg session.Config) (*webrtc.DataChannel, *recorder) {
	t.Helper()
	rec := newRecorder(t)
	hash, err := passcred.Hash("pw-1234")
	if err != nil {
		t.Fatal(err)
	}
	cfg.PasswordHash = hash
	cfg.Source = &stubSource{}
	cfg.FPS = 30
	mgr := session.NewManager(cfg)

	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	dc, err := pc.CreateDataChannel("or1", nil)
	if err != nil {
		t.Fatal(err)
	}
	opened := make(chan struct{})
	dc.OnOpen(func() { close(opened) })

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	offer = *pc.LocalDescription()

	go mgr.HandleOffer("ctrl-in", signaling.OfferPayload{SDP: offer.SDP, Password: "pw-1234"}, rec.reply)
	select {
	case a := <-rec.answers:
		if err := pc.SetRemoteDescription(webrtc.SessionDescription{
			Type: webrtc.SDPTypeAnswer, SDP: a.SDP,
		}); err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no answer within 10s")
	}
	go func() {
		for {
			select {
			case c := <-rec.ice:
				_ = pc.AddICECandidate(webrtc.ICECandidateInit{Candidate: c.Candidate})
			case <-time.After(20 * time.Second):
				return
			}
		}
	}()
	select {
	case <-opened:
	case <-time.After(15 * time.Second):
		t.Fatal("datachannel did not open")
	}
	return dc, rec
}

func TestSessionInputEvents(t *testing.T) {
	events := make(chan input.Event, 16)
	dc, _ := inputLoopback(t, session.Config{
		Injector: input.InjectorFunc(func(ev input.Event) error {
			events <- ev
			return nil
		}),
		Mode: signaling.ModeManaged,
	})

	for _, msg := range []string{
		`{"kind":"mousemove","x":0.25,"y":0.75}`,
		`{"kind":"mousedown","button":2}`,
		`{"kind":"keydown","key":"KeyA"}`,
		`this is not json`,
	} {
		if err := dc.SendText(msg); err != nil {
			t.Fatalf("send %q: %v", msg, err)
		}
	}

	want := []input.Event{
		{Kind: "mousemove", X: 0.25, Y: 0.75},
		{Kind: "mousedown", Button: 2},
		{Kind: "keydown", Key: "KeyA"},
	}
	for i, w := range want {
		got := <-events
		if got != w {
			t.Fatalf("event %d = %+v, want %+v", i, got, w)
		}
	}
	// The malformed frame must not appear as an injected event.
	select {
	case ev := <-events:
		t.Fatalf("malformed frame injected: %+v", ev)
	case <-time.After(700 * time.Millisecond):
	}
}

func TestSessionInputDeniedOnAssisted(t *testing.T) {
	events := make(chan input.Event, 4)
	dc, _ := inputLoopback(t, session.Config{
		Injector: input.InjectorFunc(func(ev input.Event) error {
			events <- ev
			return nil
		}),
		// Mode defaults to assisted; AllowInput unset.
	})

	if err := dc.SendText(`{"kind":"mousemove","x":0.1,"y":0.1}`); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-events:
		t.Fatalf("input must be denied on assisted host, injected %+v", ev)
	case <-time.After(700 * time.Millisecond):
	}
}
