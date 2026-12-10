package session_test

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"openrelay/agent/frames"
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
		ctrl:    make(chan signaling.CtrlPayload, 4),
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
// → agent PIN check → answer → ICE exchange → DataChannel → JPEG frames.
func TestSessionLoopback(t *testing.T) {
	rec := newRecorder(t)
	mgr := session.NewManager(session.Config{
		PIN:     "1234",
		FPS:     30,
		Quality: 60,
		Source:  &stubSource{},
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

	go mgr.HandleOffer("ctrl-1", signaling.OfferPayload{SDP: offer.SDP, PIN: "1234"}, rec.reply)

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

func TestSessionBadPIN(t *testing.T) {
	rec := newRecorder(t)
	mgr := session.NewManager(session.Config{
		PIN:    "9999",
		Source: &stubSource{},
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
		mgr.HandleOffer("ctrl-2", signaling.OfferPayload{SDP: offer.SDP, PIN: "1111"}, rec.reply)
	}()

	select {
	case c := <-rec.ctrl:
		if c.Event != signaling.CtrlEventSessionDenied || c.Reason != "bad-pin" {
			t.Fatalf("ctrl event %+v, want session-denied/bad-pin", c)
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

// TestSessionPinSpaces proves the PIN is whitespace-normalized on check.
func TestSessionPinSpaces(t *testing.T) {
	rec := newRecorder(t)
	mgr := session.NewManager(session.Config{
		PIN:    "12 34",
		Source: &stubSource{},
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
	go mgr.HandleOffer("ctrl-3", signaling.OfferPayload{SDP: offer.SDP, PIN: "1 2 34"}, rec.reply)
	select {
	case a := <-rec.answers:
		if a.SDP == "" {
			t.Fatal("empty answer sdp")
		}
	case <-rec.ctrl:
		t.Fatal("PIN with matching digits after whitespace trim must be accepted")
	case <-time.After(5 * time.Second):
		t.Fatal("no reply within 5s")
	}
}
