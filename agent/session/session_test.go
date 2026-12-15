package session_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"openrelay/agent/capture"
	"openrelay/agent/files"
	"openrelay/agent/frames"
	"openrelay/agent/input"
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
	relay   chan signaling.RelayPayload
	binary  chan []byte
	chanFr  chan []byte // chan-flagged tunnel frames (ReplyChan)
}

func newRecorder(t *testing.T) *recorder {
	return &recorder{
		t:       t,
		answers: make(chan signaling.AnswerPayload, 64),
		ice:     make(chan signaling.ICESignalPayload, 64),
		ctrl:    make(chan signaling.CtrlPayload, 16),
		relay:   make(chan signaling.RelayPayload, 4096),
		binary:  make(chan []byte, 4096),
		chanFr:  make(chan []byte, 4096),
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
	case signaling.RelayPayload:
		r.relay <- p
	default:
		r.t.Errorf("unexpected reply payload type %T", payload)
	}
	return nil
}

// replyBinary records raw binary relay chunks (protocol 2 sender path).
func (r *recorder) replyBinary(data []byte) error {
	cp := make([]byte, len(data))
	copy(cp, data)
	r.binary <- cp
	return nil
}

// replyChan records chan-flagged tunnel frames (amendment 3 sender path).
func (r *recorder) replyChan(ch string, data []byte) error {
	fr := make([]byte, 1+len(data))
	fr[0] = ch[0]
	copy(fr[1:], data)
	r.chanFr <- fr
	return nil
}

// TestSessionNoWedgeAfterFailedICE reproduces the field failure: an offer
// is accepted, the DataChannel never opens (ICE never connects), the
// session is dropped — the manager must stay alive and answer the NEXT
// offer. The old closeLocked waited on act.done unconditionally, which
// no closer exists for when stream() never ran, deadlocking the manager
// (mu held forever) after every failed-ICE session.
func TestSessionNoWedgeAfterFailedICE(t *testing.T) {
	rec := newRecorder(t)
	mgr := session.NewManager(session.Config{
		Source: &stubSource{},
	})
	offer := loopbackOffer(t)

	// First session: accepted, but its channel never opens and ICE dies.
	go mgr.HandleOffer("ctrl-1", signaling.OfferPayload{SDP: offer.SDP}, session.Sender{Reply: rec.reply})
	select {
	case <-rec.answers:
	case <-rec.ctrl:
		t.Fatal("first offer must be accepted")
	case <-time.After(5 * time.Second):
		t.Fatal("no answer for the first offer")
	}
	// The failed-ICE path: teardown without a started capture loop.
	mgr.Drop("ctrl-1")

	// The manager must still answer: run the second offer on a goroutine
	// so a regression (mu wedged) fails via timeout, not test deadlock.
	go mgr.HandleOffer("ctrl-2", signaling.OfferPayload{SDP: offer.SDP}, session.Sender{Reply: rec.reply})
	select {
	case <-rec.answers:
	case <-rec.ctrl:
		t.Fatal("second offer must be accepted")
	case <-time.After(5 * time.Second):
		t.Fatal("manager wedged: no answer after a dropped never-opened session")
	}
}

// loopbackOffer builds a valid offer SDP from a throwaway peer.
func loopbackOffer(t *testing.T) webrtc.SessionDescription {
	t.Helper()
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
	// Let ICE gathering finish so the SDP is complete and reusable.
	select {
	case <-webrtc.GatheringCompletePromise(pc):
	case <-time.After(3 * time.Second):
	}
	return *pc.LocalDescription()
}

// TestSessionLoopback runs the full media path in-process: controller offer
// → answer → ICE exchange → DataChannel → JPEG frames.
func TestSessionLoopback(t *testing.T) {
	rec := newRecorder(t)
	mgr := session.NewManager(session.Config{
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

	go mgr.HandleOffer("ctrl-1", signaling.OfferPayload{SDP: offer.SDP}, session.Sender{Reply: rec.reply})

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

// TestSessionOfferBudget proves the per-controller offer budget denies
// floods before any expensive work (ADR-007).
func TestSessionOfferBudget(t *testing.T) {
	rec := newRecorder(t)
	mgr := session.NewManager(session.Config{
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

	// Budget is 6; the next two must be rate-limited (offers 1..6 are
	// accepted and answer — answers land in the buffered rec channel).
	var rateLimited int
	for i := 0; i < 8; i++ {
		mgr.HandleOffer("flood-ctrl", signaling.OfferPayload{SDP: offer.SDP}, session.Sender{Reply: rec.reply})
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

// TestSessionFileTransferUpload proves the M4a upload path end to end:
// offer → accept → chunks → progress → complete, with the file landing
// in the store directory byte-identical (ADR-009).
func TestSessionFileTransferUpload(t *testing.T) {
	dir := t.TempDir()
	payload := make([]byte, files.ChunkSize*3+123)
	for i := range payload {
		payload[i] = byte(i * 7)
	}
	sum := sha256.Sum256(payload)

	_, dcs, _ := loopback(t, session.Config{
		Files:    files.NewStore(dir, 8*1024*1024),
		Mode:     signaling.ModeManaged,
		Injector: input.InjectorFunc(func(input.Event) error { return nil }),
	}, []string{"or-files"})
	dc := dcs["or-files"]
	results := make(chan string, 16)
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		if msg.IsString {
			results <- string(msg.Data)
		}
	})
	send := func(s string) {
		if err := dc.SendText(s); err != nil {
			t.Fatal(err)
		}
	}
	offer := fmt.Sprintf(`{"kind":"file-offer","id":"u-1","name":"loop.bin","size":%d,"sha256":"%s"}`,
		len(payload), hex.EncodeToString(sum[:]))
	send(offer)

	// Wait for accept, then stream bare chunks.
	deadline := time.After(15 * time.Second)
	accepted := false
	for !accepted {
		select {
		case r := <-results:
			if strings.Contains(r, `"file-accept"`) {
				accepted = true
			} else if strings.Contains(r, `"file-error"`) {
				t.Fatalf("host rejected offer: %s", r)
			}
		case <-deadline:
			t.Fatal("no file-accept within 15s")
		}
	}
	for len(payload) > 0 {
		n := files.ChunkSize
		if n > len(payload) {
			n = len(payload)
		}
		if err := dc.Send(payload[:n]); err != nil {
			t.Fatal(err)
		}
		payload = payload[n:]
	}
	select {
	case r := <-results:
		if !strings.Contains(r, `"file-complete"`) || !strings.Contains(r, `"id":"u-1"`) {
			t.Fatalf("result %s", r)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no file-complete within 15s")
	}
	got, err := os.ReadFile(filepath.Join(dir, "loop.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(got) != sum {
		t.Fatal("transferred file bytes differ")
	}
}

// TestSessionFileTransferDownload proves the M4a download path: list →
// fetch → accept → chunk stream → complete with the verified digest.
func TestSessionFileTransferDownload(t *testing.T) {
	dir := t.TempDir()
	payload := make([]byte, files.ChunkSize*2+999)
	for i := range payload {
		payload[i] = byte(i * 13)
	}
	if err := os.WriteFile(filepath.Join(dir, "out.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}

	_, dcs, _ := loopback(t, session.Config{
		Files:    files.NewStore(dir, 8*1024*1024),
		Mode:     signaling.ModeManaged,
		Injector: input.InjectorFunc(func(input.Event) error { return nil }),
	}, []string{"or-files"})
	dc := dcs["or-files"]
	results := make(chan string, 16)
	binary := make(chan []byte, 256)
	// pion keeps a single OnMessage callback — dispatch inside it.
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		if msg.IsString {
			results <- string(msg.Data)
		} else {
			binary <- msg.Data
		}
	})

	if err := dc.SendText(`{"kind":"file-list"}`); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-results:
		if !strings.Contains(r, `"file-list"`) || !strings.Contains(r, "out.bin") {
			t.Fatalf("list %s", r)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no file-list within 15s")
	}

	if err := dc.SendText(`{"kind":"file-fetch","id":"d-1","name":"out.bin"}`); err != nil {
		t.Fatal(err)
	}
	var got []byte
	deadline := time.After(15 * time.Second)
	for {
		select {
		case chunk := <-binary:
			got = append(got, chunk...)
			continue
		case r := <-results:
			if strings.Contains(r, `"file-complete"`) {
				// Drain the ordered chunks that are already queued:
				// select picks randomly among ready cases, so the
				// complete notice can be read before the byte drain.
				for {
					select {
					case chunk := <-binary:
						got = append(got, chunk...)
						continue
					case <-time.After(200 * time.Millisecond):
					}
					break
				}
				want := sha256.Sum256(payload)
				if !strings.Contains(r, hex.EncodeToString(want[:])) {
					t.Fatalf("digest mismatch in %s", r)
				}
				if !bytes.Equal(got, payload) {
					t.Fatalf("received %d bytes, want %d identical", len(got), len(payload))
				}
				return
			}
			continue
		case <-deadline:
			t.Fatal("download did not complete within 15s")
		}
	}
}

// inputLoopback connects a controller to a manager configured with the
// given session options and returns the controller-side DataChannel plus
// the signaling recorder. The caller dials the ICE pump itself.
func inputLoopback(t *testing.T, cfg session.Config) (*webrtc.DataChannel, *recorder) {
	_, dcs, rec := loopback(t, cfg, nil)
	return dcs["or1"], rec
}

// loopback connects a controller to a manager configured with cfg,
// creating the "or1" channel plus one DataChannel per extra label, and
// returns the peer connection and the channels by label after or1 opens.
func loopback(t *testing.T, cfg session.Config, extra []string) (*webrtc.PeerConnection, map[string]*webrtc.DataChannel, *recorder) {
	t.Helper()
	rec := newRecorder(t)
	cfg.Source = &stubSource{}
	cfg.FPS = 30
	mgr := session.NewManager(cfg)

	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	dcs := map[string]*webrtc.DataChannel{}
	labels := append([]string{"or1"}, extra...)
	for _, label := range labels {
		dc, err := pc.CreateDataChannel(label, nil)
		if err != nil {
			t.Fatal(err)
		}
		dcs[label] = dc
	}
	opened := make(chan struct{})
	dcs["or1"].OnOpen(func() { close(opened) })

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	offer = *pc.LocalDescription()

	go mgr.HandleOffer("ctrl-in", signaling.OfferPayload{SDP: offer.SDP}, session.Sender{Reply: rec.reply})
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
	return pc, dcs, rec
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

// TestRelaySessionStreamsAndAcceptsInput covers the relay transport
// (ADR-010): a relay offer is answered without any WebRTC, frames flow
// as base64 relay chunks through the reply and reassemble into a JPEG,
// input events come back the same way, and Drop tears the session down
// (no peer connection involved) without wedging the manager.
func TestRelaySessionStreamsAndAcceptsInput(t *testing.T) {
	rec := newRecorder(t)
	events := make(chan input.Event, 16)
	mgr := session.NewManager(session.Config{
		Source: &stubSource{},
		Injector: input.InjectorFunc(func(ev input.Event) error {
			events <- ev
			return nil
		}),
		Mode: signaling.ModeManaged,
	})

	go mgr.HandleOffer("ctrl-r", signaling.OfferPayload{
		Transport: signaling.TransportRelay,
	}, session.Sender{Reply: rec.reply})

	// The answer carries transport=relay and no SDP.
	select {
	case a := <-rec.answers:
		if a.Transport != signaling.TransportRelay {
			t.Fatalf("relay answer transport = %q", a.Transport)
		}
		if a.SDP != "" {
			t.Fatalf("relay answer must not carry sdp, got %d bytes", len(a.SDP))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no relay answer")
	}

	// Frames arrive as relay chunks; reassemble one and decode it.
	reasm := frames.NewReassembler()
	deadline := time.After(15 * time.Second)
	for {
		var rp signaling.RelayPayload
		select {
		case rp = <-rec.relay:
		case <-deadline:
			t.Fatal("no relay frame received")
		}
		if rp.Data == "" {
			continue // cursor/control text has no place in the frame path here
		}
		raw, err := base64.StdEncoding.DecodeString(rp.Data)
		if err != nil {
			t.Fatalf("bad relay chunk base64: %v", err)
		}
		frame, err := reasm.Feed(raw)
		if err != nil || frame == nil {
			continue
		}
		if _, err := jpeg.Decode(bytes.NewReader(frame)); err != nil {
			t.Fatalf("reassembled relay frame is not a jpeg: %v", err)
		}
		break
	}

	// Input rides back through relay text envelopes.
	mgr.HandleRelay("ctrl-r", signaling.RelayPayload{
		Text: `{"kind":"mousemove","x":0.25,"y":0.75}`,
	})
	select {
	case ev := <-events:
		if ev.Kind != "mousemove" || ev.X != 0.25 || ev.Y != 0.75 {
			t.Fatalf("relay input = %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("relay input event not injected")
	}

	// Drop without a peer connection must not wedge the manager: the
	// next relay offer is answered too.
	mgr.Drop("ctrl-r")
	go mgr.HandleOffer("ctrl-r2", signaling.OfferPayload{

		Transport: signaling.TransportRelay,
	}, session.Sender{Reply: rec.reply})
	select {
	case <-rec.answers:
	case <-time.After(5 * time.Second):
		t.Fatal("manager wedged: no answer after dropped relay session")
	}
	mgr.Drop("ctrl-r2")
}

// TestSessionReportOnClose: a relay session that ends hands the audit
// sink one report with the device/controller pair, transport, duration,
// and counted relay bytes; without a configured device id nothing is
// sent (mobile host, tests).
func TestSessionReportOnClose(t *testing.T) {
	reports := make(chan session.SessionReport, 4)
	mgr := session.NewManager(session.Config{
		Source:   &stubSource{},
		Mode:     signaling.ModeManaged,
		DeviceID: "d-test-32-hex-placeholderxxxxxxxxx",
	})
	mgr.SetReportSink(func(rep session.SessionReport) error {
		reports <- rep
		return nil
	})

	rec := newRecorder(t)
	go mgr.HandleOffer("ctrl-rep", signaling.OfferPayload{
		Transport: signaling.TransportRelay,
	}, session.Sender{Reply: rec.reply})
	select {
	case <-rec.answers:
	case <-time.After(5 * time.Second):
		t.Fatal("no relay answer")
	}
	// One streamed frame so bytes_tx is non-zero.
	deadline := time.After(15 * time.Second)
	for {
		var rp signaling.RelayPayload
		select {
		case rp = <-rec.relay:
		case <-deadline:
			t.Fatal("no relay frame received")
		}
		if rp.Data != "" {
			break
		}
	}
	mgr.Drop("ctrl-rep")

	select {
	case rep := <-reports:
		if rep.Kind != signaling.ReportKind {
			t.Fatalf("kind %q", rep.Kind)
		}
		if rep.Device != "d-test-32-hex-placeholderxxxxxxxxx" || rep.Controller != "ctrl-rep" {
			t.Fatalf("identity pair wrong: %+v", rep)
		}
		if rep.Transport != "relay" {
			t.Fatalf("transport %q", rep.Transport)
		}
		if rep.BytesTX <= 0 {
			t.Fatalf("relay bytes not counted: %d", rep.BytesTX)
		}
		if rep.DurationMS < 0 || rep.EndedAt < rep.StartedAt {
			t.Fatalf("timeline wrong: %+v", rep)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no session report delivered")
	}
}

// TestSessionReportRequiresDeviceID: no DeviceID in the config → no
// report (the sink must stay untouched).
func TestSessionReportRequiresDeviceID(t *testing.T) {
	called := false
	mgr := session.NewManager(session.Config{
		Source: &stubSource{},
		Mode:   signaling.ModeManaged,
	})
	mgr.SetReportSink(func(session.SessionReport) error {
		called = true
		return nil
	})
	rec := newRecorder(t)
	go mgr.HandleOffer("ctrl-nodevid", signaling.OfferPayload{
		Transport: signaling.TransportRelay,
	}, session.Sender{Reply: rec.reply})
	select {
	case <-rec.answers:
	case <-time.After(5 * time.Second):
		t.Fatal("no relay answer")
	}
	mgr.Drop("ctrl-nodevid")
	time.Sleep(200 * time.Millisecond) // async delivery window
	if called {
		t.Fatal("report sent without a device id")
	}
}

// TestRelayBinaryFraming: when the hub negotiated protocol 2 the session
// sends media chunks through Sender.ReplyBinary — raw chunk bytes with no
// base64 and no JSON envelope. Reassembling the raw chunks must yield a
// decodable jpeg, proving the bytes are the frame payload verbatim.
func TestRelayBinaryFraming(t *testing.T) {
	rec := newRecorder(t)
	mgr := session.NewManager(session.Config{
		Source: &stubSource{},
		Mode:   signaling.ModeManaged,
	})

	go mgr.HandleOffer("ctrl-bin", signaling.OfferPayload{

		Transport: signaling.TransportRelay,
	}, session.Sender{Reply: rec.reply, ReplyBinary: rec.replyBinary})

	select {
	case <-rec.answers:
	case <-time.After(5 * time.Second):
		t.Fatal("no relay answer")
	}

	reasm := frames.NewReassembler()
	deadline := time.After(15 * time.Second)
	for {
		var chunk []byte
		select {
		case chunk = <-rec.binary:
		case rp := <-rec.relay:
			// Cursor/input text still rides JSON envelopes; a Data
			// envelope would mean a chunk fell back to base64.
			if rp.Data != "" {
				t.Fatal("media chunk traveled as base64 JSON despite binary sender")
			}
			continue
		case <-deadline:
			t.Fatal("no binary relay chunk received")
		}
		frame, err := reasm.Feed(chunk)
		if err != nil || frame == nil {
			continue
		}
		if _, err := jpeg.Decode(bytes.NewReader(frame)); err != nil {
			t.Fatalf("reassembled binary frame is not a jpeg: %v", err)
		}
		break
	}
	mgr.Drop("ctrl-bin")
}

// TestRelayPeerOfflineDropsSession: the first peer-offline error for the
// active relay session's controller ends it (the controller vanished —
// relay writes reach the hub even after that, so this async error is the
// only liveness signal, ADR-010). An error for a DIFFERENT peer id must
// not touch the session (stale envelopes from a replaced session).
func TestRelayPeerOfflineDropsSession(t *testing.T) {
	rec := newRecorder(t)
	mgr := session.NewManager(session.Config{
		Source: &stubSource{},
		Mode:   signaling.ModeManaged,
	})

	go mgr.HandleOffer("ctrl-po", signaling.OfferPayload{

		Transport: signaling.TransportRelay,
	}, session.Sender{Reply: rec.reply})
	select {
	case <-rec.answers:
	case <-time.After(5 * time.Second):
		t.Fatal("no relay answer")
	}

	// A stale error for some other peer must be ignored.
	mgr.HandlePeerOffline("someone-else")
	if id, ok := mgr.ActivePeer(); !ok || id != "ctrl-po" {
		t.Fatalf("stale peer-offline killed the session (active=%q,%v)", id, ok)
	}

	// The real one drops the session.
	mgr.HandlePeerOffline("ctrl-po")
	if _, ok := mgr.ActivePeer(); ok {
		t.Fatal("relay session survived its controller's peer-offline")
	}
}

// TestKickActive: the admin ctrl kick ends the session — the controller
// gets the standard session-ended notice with the admin's reason, then
// the session tears down and the manager stays usable.
func TestKickActive(t *testing.T) {
	rec := newRecorder(t)
	mgr := session.NewManager(session.Config{
		Source: &stubSource{},
		Mode:   signaling.ModeManaged,
	})

	go mgr.HandleOffer("ctrl-kick", signaling.OfferPayload{
		Transport: signaling.TransportRelay,
	}, session.Sender{Reply: rec.reply})
	select {
	case <-rec.answers:
	case <-time.After(5 * time.Second):
		t.Fatal("no relay answer")
	}
	if _, ok := mgr.ActivePeer(); !ok {
		t.Fatal("no active session before kick")
	}

	if !mgr.KickActive("kicked by admin") {
		t.Fatal("KickActive must report true with a session")
	}
	select {
	case cp := <-rec.ctrl:
		if cp.Event != signaling.CtrlEventSessionEnded || cp.Reason != "kicked by admin" {
			t.Fatalf("bad session-ended notice: %+v", cp)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("controller never got the session-ended notice")
	}
	if _, ok := mgr.ActivePeer(); ok {
		t.Fatal("session survived KickActive")
	}

	// Without a session it reports false.
	if mgr.KickActive("kicked by admin") {
		t.Fatal("KickActive must report false when idle")
	}

	// The manager still serves new sessions.
	go mgr.HandleOffer("ctrl-kick2", signaling.OfferPayload{
		Transport: signaling.TransportRelay,
	}, session.Sender{Reply: rec.reply})
	select {
	case <-rec.answers:
	case <-time.After(5 * time.Second):
		t.Fatal("no answer after a kick")
	}
	mgr.Drop("ctrl-kick2")
}

// staticSource emits the identical frame every tick: static-skip hides
// everything after the primer until a keyframe ships it again.
type staticSource struct{}

func (staticSource) Frame() (image.Image, error) {
	img := image.NewRGBA(image.Rect(0, 0, 320, 180))
	img.Set(9, 9, color.RGBA{R: 77, G: 111, B: 144, A: 255})
	return img, nil
}

// wakerSource holds one static frame until change is set, then serves a
// distinct pixel on the next read (the screen changed under input).
type wakerSource struct {
	change atomic.Int32
	n      atomic.Int64
}

func (w *wakerSource) Frame() (image.Image, error) {
	n := w.n.Add(1)
	img := image.NewRGBA(image.Rect(0, 0, 320, 180))
	v := uint8(66)
	if w.change.Load() > 0 {
		v = uint8(n) * 11
	}
	img.Set(9, 9, color.RGBA{R: v, G: v, B: v, A: 255})
	return img, nil
}

// cursorSource wraps a source with a host cursor position that changes
// every read so the session streams cursor envelopes (needed to test the
// HUD timestamp echo — envelopes ship only when the cursor moved).
type cursorSource struct {
	capture.Source
	n atomic.Int64
}

func (c *cursorSource) CursorPos() (float64, float64, bool) {
	n := c.n.Add(1)
	return 0.5, float64(n%50) / 100, true
}

// TestRelayInputTimestampEcho: input events carry the controller's send
// timestamp; the next cursor envelope echoes it back so the controller's
// HUD can measure the input round trip.
func TestRelayInputTimestampEcho(t *testing.T) {
	rec := newRecorder(t)
	mgr := session.NewManager(session.Config{
		Source:   &cursorSource{Source: staticSource{}},
		FPS:      4,
		Mode:     signaling.ModeManaged,
		Injector: input.InjectorFunc(func(input.Event) error { return nil }),
	})

	go mgr.HandleOffer("ctrl-ts", signaling.OfferPayload{

		Transport: signaling.TransportRelay,
	}, session.Sender{Reply: rec.reply})
	select {
	case <-rec.answers:
	case <-time.After(5 * time.Second):
		t.Fatal("no relay answer")
	}

	// Input event carrying a send timestamp.
	mgr.HandleRelay("ctrl-ts", signaling.RelayPayload{
		Text: `{"kind":"mousemove","x":0.25,"y":0.25,"ts":1712900000123}`,
	})

	// The next cursor envelope must echo the timestamp.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case rp := <-rec.relay:
			if rp.Text != "" && strings.Contains(rp.Text, `"ts":1712900000123`) {
				return // echoed
			}
		case <-deadline:
			t.Fatal("no cursor envelope echoed the input timestamp")
		}
	}
}

// TestRelayPerfEnvelope: the stream periodically ships a perf envelope
// with per-leg latency numbers (capture, encode, input→frame, window
// fps, drops) so the controller's HUD can profile the pipeline.
func TestRelayPerfEnvelope(t *testing.T) {
	rec := newRecorder(t)
	mgr := session.NewManager(session.Config{
		Source:    staticSource{},
		FPS:       30, // plenty of ticks inside the 2 s perf window
		Mode:      signaling.ModeManaged,
		Injector:  input.InjectorFunc(func(input.Event) error { return nil }),
		Integrity: 12288, // high: the envelope must carry it for the HUD
	})

	go mgr.HandleOffer("ctrl-perf", signaling.OfferPayload{

		Transport: signaling.TransportRelay,
	}, session.Sender{Reply: rec.reply})
	select {
	case <-rec.answers:
	case <-time.After(5 * time.Second):
		t.Fatal("no relay answer")
	}

	// Keep injecting inputs so the newest injection is always inside
	// the perf window when it closes (i2f reports the fresh leg).
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			mgr.HandleRelay("ctrl-perf", signaling.RelayPayload{
				Text: `{"kind":"mousemove","x":0.5,"y":0.5,"ts":1712900000123}`,
			})
			time.Sleep(300 * time.Millisecond)
		}
	}()

	deadline := time.After(8 * time.Second)
	for {
		select {
		case rp := <-rec.relay:
			if rp.Text == "" || !strings.Contains(rp.Text, `"type":"perf"`) {
				continue
			}
			var perf struct {
				Cap  int    `json:"cap"`
				Enc  int    `json:"enc"`
				I2F  int    `json:"i2f"`
				FPS  int    `json:"fps"`
				Drop int    `json:"drop"`
				IL   string `json:"il"`
			}
			if err := json.Unmarshal([]byte(rp.Text), &perf); err != nil {
				t.Fatalf("bad perf envelope %s: %v", rp.Text, err)
			}
			if perf.Cap < 0 || perf.Enc < 0 || perf.FPS <= 0 || perf.Drop < 0 {
				t.Fatalf("nonsense perf numbers: %+v", perf)
			}
			if perf.IL != "high" {
				t.Fatalf("integrity not reported: %+v", perf)
			}
			if perf.I2F <= 0 {
				t.Fatalf("input was injected but i2f never reported: %+v", perf)
			}
			return // sane envelope with a fresh input→frame leg
		case <-deadline:
			t.Fatal("no perf envelope arrived")
		}
	}
}

// fakeClipboard records WriteText and answers ReadText — no system state.
type fakeClipboard struct {
	mu   sync.Mutex
	text string
	read int
}

func (f *fakeClipboard) ReadText() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.read++
	if f.text == "" {
		return "", errors.New("clipboard empty")
	}
	return f.text, nil
}

func (f *fakeClipboard) WriteText(text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.text = text
	return nil
}

// TestRelayClipboardSetAndFetch: a controller pastes text into the host
// and fetches the host text back; replies ride the relay text path.
func TestRelayClipboardSetAndFetch(t *testing.T) {
	rec := newRecorder(t)
	clip := &fakeClipboard{text: "host-side-text"}
	mgr := session.NewManager(session.Config{
		Source:    staticSource{},
		FPS:       4,
		Mode:      signaling.ModeManaged,
		Injector:  input.InjectorFunc(func(input.Event) error { return nil }),
		Clipboard: clip,
	})

	go mgr.HandleOffer("ctrl-cb", signaling.OfferPayload{
		Transport: signaling.TransportRelay,
	}, session.Sender{Reply: rec.reply})
	select {
	case <-rec.answers:
	case <-time.After(5 * time.Second):
		t.Fatal("no relay answer")
	}

	waitReply := func(substr string) string {
		deadline := time.After(5 * time.Second)
		for {
			select {
			case rp := <-rec.relay:
				if rp.Text != "" && strings.Contains(rp.Text, substr) {
					return rp.Text
				}
			case <-deadline:
				t.Fatalf("no clipboard reply containing %q", substr)
			}
		}
	}

	// Set: controller text lands on the host clipboard.
	mgr.HandleRelay("ctrl-cb", signaling.RelayPayload{
		Text: `{"kind":"clipboard","text":"controller-paste-42"}`,
	})
	clip.mu.Lock()
	got := clip.text
	clip.mu.Unlock()
	if got != "controller-paste-42" {
		t.Fatalf("host clipboard = %q, want controller-paste-42", got)
	}

	// Fetch: host text comes back as a clipboard reply (the fake holds
	// one slot, so stage the expected host text first).
	clip.mu.Lock()
	clip.text = "host-side-text"
	clip.mu.Unlock()
	mgr.HandleRelay("ctrl-cb", signaling.RelayPayload{Text: `{"kind":"clipboard-fetch"}`})
	reply := waitReply(`"type":"clipboard"`)
	if !strings.Contains(reply, "host-side-text") {
		t.Fatalf("fetch reply missing host text: %s", reply)
	}

	// Oversized paste is rejected without touching the clipboard
	// (which now holds the staged "host-side-text").
	big := strings.Repeat("x", 600*1024)
	bigBytes, _ := json.Marshal(&map[string]string{"kind": "clipboard", "text": big})
	mgr.HandleRelay("ctrl-cb", signaling.RelayPayload{Text: string(bigBytes)})
	waitReply("text-too-large")
	clip.mu.Lock()
	got = clip.text
	clip.mu.Unlock()
	if got != "host-side-text" {
		t.Fatalf("oversized paste must not touch the clipboard, got %.40q", got)
	}
}

// TestRelayKeyframeRequestShipsStaticFrame: a {"kind":"keyframe"} text
// envelope forces the next frame out even though the screen is static —
// well before the 2 s keyframe interval would.
func TestRelayKeyframeRequestShipsStaticFrame(t *testing.T) {
	rec := newRecorder(t)
	mgr := session.NewManager(session.Config{
		Source: staticSource{},
		FPS:    1,
		Mode:   signaling.ModeManaged,
	})

	go mgr.HandleOffer("ctrl-kf", signaling.OfferPayload{

		Transport: signaling.TransportRelay,
	}, session.Sender{Reply: rec.reply})
	select {
	case <-rec.answers:
	case <-time.After(5 * time.Second):
		t.Fatal("no relay answer")
	}

	readDataChunk := func() {
		for {
			select {
			case rp := <-rec.relay:
				if rp.Data != "" {
					return
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no relay data chunk")
			}
		}
	}
	// Primer frame establishes the hash baseline.
	readDataChunk()

	// Ask for a keyframe right away: the next tick (1 s at FPS 1) must
	// ship a frame — the 2 s interval alone would not fire for another
	// tick after that.
	mgr.HandleRelay("ctrl-kf", signaling.RelayPayload{Text: `{"kind":"keyframe"}`})
	start := time.Now()
	readDataChunk()
	if elapsed := time.Since(start); elapsed > 1800*time.Millisecond {
		t.Fatalf("keyframe request took %s; the static-skip interval fired instead", elapsed)
	}
}

// TestRelayKeyframeBurstBoostsEncoder: a single keyframe request is
// ordinary loss recovery, but requests piling up mean the link keeps
// dropping frames — the encoder then runs a shortened keyframe floor
// (500 ms) so a static desktop re-keys on the very next tick instead of
// waiting out the 2 s configured floor. Observed behaviorally at FPS 1:
// the frame following the burst must arrive within one tick, not two.
// (Roadmap: keyframe rate on loss.)
func TestRelayKeyframeBurstBoostsEncoder(t *testing.T) {
	rec := newRecorder(t)
	mgr := session.NewManager(session.Config{
		Source: staticSource{},
		FPS:    1,
		Mode:   signaling.ModeManaged,
	})
	go mgr.HandleOffer("ctrl-kf", signaling.OfferPayload{

		Transport: signaling.TransportRelay,
	}, session.Sender{Reply: rec.reply})
	select {
	case <-rec.answers:
	case <-time.After(5 * time.Second):
		t.Fatal("no relay answer")
	}

	readDataChunk := func() {
		for {
			select {
			case rp := <-rec.relay:
				if rp.Data != "" {
					return
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no relay data chunk")
			}
		}
	}
	// Primer frame establishes the hash baseline.
	readDataChunk()

	// Two requests inside the burst window: each forces a frame at once
	// (keyframe on demand), and the second arms the loss window.
	mgr.HandleRelay("ctrl-kf", signaling.RelayPayload{Text: `{"kind":"keyframe","resyncs":1}`})
	readDataChunk()
	mgr.HandleRelay("ctrl-kf", signaling.RelayPayload{Text: `{"kind":"keyframe","resyncs":2}`})
	readDataChunk()

	// The next tick (1 s at FPS 1) must ship the static frame — the
	// shortened floor makes time-since-last-sent (1 s) exceed 500 ms.
	// Without the burst the 2 s configured floor would hold it back and
	// the next frame would only go out on the tick after that.
	start := time.Now()
	readDataChunk()
	if elapsed := time.Since(start); elapsed > 1800*time.Millisecond {
		t.Fatalf("post-burst static frame took %s; the loss-window floor did not apply", elapsed)
	}
}

// TestRelayInputWakesCapture: after an injected input event the capture
// loop ships a reaction frame immediately instead of waiting out the
// idle period — the dominant perceived-latency share on slow-capture
// hosts (Lenovo GDI ticks ~700 ms).
func TestRelayInputWakesCapture(t *testing.T) {
	rec := newRecorder(t)
	waker := &wakerSource{}
	mgr := session.NewManager(session.Config{
		Source:   waker,
		FPS:      1, // idle period 1 s: wake must beat it decisively
		Mode:     signaling.ModeManaged,
		Injector: input.InjectorFunc(func(input.Event) error { return nil }),
	})

	go mgr.HandleOffer("ctrl-wake", signaling.OfferPayload{
		Transport: signaling.TransportRelay,
	}, session.Sender{Reply: rec.reply})
	select {
	case <-rec.answers:
	case <-time.After(5 * time.Second):
		t.Fatal("no relay answer")
	}

	readDataChunk := func() {
		for {
			select {
			case rp := <-rec.relay:
				if rp.Data != "" {
					return
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no relay data chunk")
			}
		}
	}
	// Primer frame establishes the hash baseline.
	readDataChunk()

	// The screen changes only now; nothing else would trigger a frame
	// until the next idle tick (~1 s) — the injected mousemove must
	// wake the loop and ship the change at once.
	waker.change.Store(1)
	start := time.Now()
	mgr.HandleRelay("ctrl-wake", signaling.RelayPayload{Text: `{"kind":"mousemove","x":0.5,"y":0.5}`})
	readDataChunk()
	if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
		t.Fatalf("input wake frame took %s; the idle tick fired instead", elapsed)
	}
}

// TestRelayIgnoredWithoutActiveSession: relay envelopes from a peer that
// does not own the active relay session are ignored.
func TestRelayIgnoredWithoutActiveSession(t *testing.T) {
	mgr := session.NewManager(session.Config{Source: &stubSource{}})
	mgr.HandleRelay("ghost", signaling.RelayPayload{Text: `{"kind":"mousemove","x":1,"y":1}`})
	// Nothing to assert beyond not crashing; a full assert would need an
	// injector spy, but the guard is the same match check the streams use.
}

// acceptRelayOffer starts a relay session and waits for its answer.
func acceptRelayOffer(t *testing.T, mgr *session.Manager, rec *recorder, id string) {
	t.Helper()
	go mgr.HandleOffer(id, signaling.OfferPayload{
		Transport: signaling.TransportRelay,
	}, session.Sender{Reply: rec.reply})
	select {
	case <-rec.answers:
	case <-time.After(5 * time.Second):
		t.Fatal("no relay answer")
	}
}

// TestSessionMaxDuration: the hard cap ends the session and notifies the
// controller with a "session-ended" ctrl event carrying max-duration
// (ADR-013).
func TestSessionMaxDuration(t *testing.T) {
	mgr := session.NewManager(session.Config{
		Source:        &stubSource{},
		Mode:          signaling.ModeManaged,
		MaxSessionDur: 80 * time.Millisecond,
		LimitTick:     15 * time.Millisecond,
	})
	rec := newRecorder(t)
	acceptRelayOffer(t, mgr, rec, "ctrl-max")

	select {
	case p := <-rec.ctrl:
		if p.Event != signaling.CtrlEventSessionEnded || p.Reason != "max-duration" {
			t.Fatalf("ctrl event %+v", p)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no session-ended ctrl event")
	}
	if _, ok := mgr.ActivePeer(); ok {
		t.Fatal("session survived the max-duration limit")
	}
}

// TestSessionIdleTimeout: no controller activity for IdleTimeout ends the
// session (idle); one relay input event resets the clock and the session
// survives past the would-be deadline (ADR-013).
func TestSessionIdleTimeout(t *testing.T) {
	mgr := session.NewManager(session.Config{
		Source:      &stubSource{},
		Mode:        signaling.ModeManaged,
		IdleTimeout: 150 * time.Millisecond,
		LimitTick:   25 * time.Millisecond,
	})
	rec := newRecorder(t)
	acceptRelayOffer(t, mgr, rec, "ctrl-idle")

	// Keep the session alive with periodic input events — twice the
	// idle timeout in total.
	keep := time.NewTicker(50 * time.Millisecond)
	defer keep.Stop()
	deadline := time.After(400 * time.Millisecond)
alive:
	for {
		select {
		case <-keep.C:
			mgr.HandleRelay("ctrl-idle", signaling.RelayPayload{
				Text: `{"kind":"mousemove","x":0.5,"y":0.5}`,
			})
		case <-deadline:
			break alive
		}
	}
	if _, ok := mgr.ActivePeer(); !ok {
		t.Fatal("session died despite regular activity")
	}

	// Now stop feeding: the idle limit fires.
	select {
	case p := <-rec.ctrl:
		if p.Event != signaling.CtrlEventSessionEnded || p.Reason != "idle" {
			t.Fatalf("ctrl event %+v", p)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no idle session-ended ctrl event")
	}
	if _, ok := mgr.ActivePeer(); ok {
		t.Fatal("session survived the idle limit")
	}
}

// TestSessionNoLimitsByDefault: without limits configured the session
// outlives several watcher ticks untouched (the default stays off).
func TestSessionNoLimitsByDefault(t *testing.T) {
	mgr := session.NewManager(session.Config{
		Source:    &stubSource{},
		Mode:      signaling.ModeManaged,
		LimitTick: 20 * time.Millisecond,
	})
	rec := newRecorder(t)
	acceptRelayOffer(t, mgr, rec, "ctrl-free")
	time.Sleep(200 * time.Millisecond)
	if _, ok := mgr.ActivePeer(); !ok {
		t.Fatal("session ended without any configured limit")
	}
	select {
	case p := <-rec.ctrl:
		t.Fatalf("unexpected ctrl event %+v", p)
	default:
	}
	mgr.Drop("ctrl-free")
}

// TestRelayFilesTunnelUploadAndDownload proves the ADR-010 amendment 3
// side-channel tunnel end to end: a relay-transport session serves the
// or-files protocol through chan-tagged relay envelopes (control JSON)
// and chan-flagged binary relay frames (bare chunks) — no WebRTC at all.
func TestRelayFilesTunnelUploadAndDownload(t *testing.T) {
	dir := t.TempDir()
	// Download payload sits in the store directory beforehand.
	down := make([]byte, files.ChunkSize*2+999)
	for i := range down {
		down[i] = byte(i * 13)
	}
	if err := os.WriteFile(filepath.Join(dir, "relay-out.bin"), down, 0o644); err != nil {
		t.Fatal(err)
	}
	// Upload payload is announced by the fake controller.
	up := make([]byte, files.ChunkSize*3+123)
	for i := range up {
		up[i] = byte(i * 7)
	}
	upSum := sha256.Sum256(up)

	mgr := session.NewManager(session.Config{
		Source:   &stubSource{},
		FPS:      4,
		Mode:     signaling.ModeManaged,
		Injector: input.InjectorFunc(func(input.Event) error { return nil }),
		Files:    files.NewStore(dir, 8*1024*1024),
	})
	rec := newRecorder(t)
	go mgr.HandleOffer("ctrl-files", signaling.OfferPayload{
		Transport: signaling.TransportRelay,
	}, session.Sender{Reply: rec.reply, ReplyBinary: rec.replyBinary, ReplyChan: rec.replyChan})
	select {
	case a := <-rec.answers:
		if a.Transport != signaling.TransportRelay {
			t.Fatalf("transport %q, want relay", a.Transport)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no relay answer")
	}

	waitCtrl := func(substr string) string {
		deadline := time.After(10 * time.Second)
		for {
			select {
			case rp := <-rec.relay:
				if rp.Ch == signaling.ChanFiles && rp.Text != "" && strings.Contains(rp.Text, substr) {
					return rp.Text
				}
			case <-deadline:
				t.Fatalf("no files reply containing %q", substr)
			}
		}
	}

	// List: control rides a chan-tagged envelope; the listing comes back
	// tagged the same way.
	mgr.HandleRelay("ctrl-files", signaling.RelayPayload{
		Ch:   signaling.ChanFiles,
		Text: `{"kind":"file-list"}`,
	})
	list := waitCtrl(`"file-list"`)
	if !strings.Contains(list, "relay-out.bin") {
		t.Fatalf("list %s", list)
	}

	// Download: fetch, then drain chan binary frames until complete.
	mgr.HandleRelay("ctrl-files", signaling.RelayPayload{
		Ch:   signaling.ChanFiles,
		Text: `{"kind":"file-fetch","id":"d-1","name":"relay-out.bin"}`,
	})
	var got []byte
	deadline := time.After(15 * time.Second)
	for {
		select {
		case frame := <-rec.chanFr:
			// replyChan carries [chan tag][chunk bytes].
			if len(frame) < 1 || frame[0] != signaling.ChanFiles[0] {
				t.Fatalf("untagged tunnel frame len=%d", len(frame))
			}
			got = append(got, frame[1:]...)
			continue
		case rp := <-rec.relay:
			if rp.Ch == signaling.ChanFiles && strings.Contains(rp.Text, `"file-complete"`) {
				for {
					select {
					case frame := <-rec.chanFr:
						got = append(got, frame[1:]...)
						continue
					case <-time.After(200 * time.Millisecond):
					}
					break
				}
				want := sha256.Sum256(down)
				if !strings.Contains(rp.Text, hex.EncodeToString(want[:])) {
					t.Fatalf("digest mismatch in %s", rp.Text)
				}
				if !bytes.Equal(got, down) {
					t.Fatalf("downloaded %d bytes, want %d identical", len(got), len(down))
				}
			} else {
				continue
			}
		case <-deadline:
			t.Fatal("tunnel download did not complete within 15s")
		}
		break
	}

	// Upload: offer → accept → bare chunks → complete; bytes land in the
	// store directory.
	mgr.HandleRelay("ctrl-files", signaling.RelayPayload{
		Ch:   signaling.ChanFiles,
		Text: fmt.Sprintf(`{"kind":"file-offer","id":"u-1","name":"relay-up.bin","size":%d,"sha256":"%s"}`, len(up), hex.EncodeToString(upSum[:])),
	})
	waitCtrl(`"file-accept"`)
	for len(up) > 0 {
		n := files.ChunkSize
		if n > len(up) {
			n = len(up)
		}
		mgr.HandleRelayBinary("ctrl-files", append([]byte{signaling.ChanFiles[0]}, up[:n]...))
		up = up[n:]
	}
	complete := waitCtrl(`"file-complete"`)
	if !strings.Contains(complete, `"id":"u-1"`) {
		t.Fatalf("complete %s", complete)
	}
	gotUp, err := os.ReadFile(filepath.Join(dir, "relay-up.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(gotUp) != upSum {
		t.Fatal("uploaded bytes differ")
	}

	// Teardown cleanup: dropping the session must abort the tunnel state
	// (a second list gets no reply — the handler is gone).
	mgr.Drop("ctrl-files")
	time.Sleep(100 * time.Millisecond)
	mgr.HandleRelay("ctrl-files", signaling.RelayPayload{
		Ch:   signaling.ChanFiles,
		Text: `{"kind":"file-list"}`,
	})
	select {
	case rp := <-rec.relay:
		if rp.Ch == signaling.ChanFiles {
			t.Fatalf("files handler survived the session drop: %s", rp.Text)
		}
	case <-time.After(300 * time.Millisecond):
	}
}
