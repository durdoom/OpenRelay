package session

import (
	"image"
	"image/color"
	"sync"
	"testing"
	"time"

	"openrelay/agent/input"
	"openrelay/internal/signaling"
)

// --- geometry math ---

func TestRemapToVirtual(t *testing.T) {
	const eps = 1e-9
	// Identity when the display fills the virtual desktop.
	if got := remapToVirtual(0.5, 0, 1920, 0, 1920); got-0.5 > eps {
		t.Fatalf("identity remap: %v", got)
	}
	// Primary is the left half of a side-by-side pair: its center (0.5)
	// lands at 0.25 of the virtual desktop.
	if got := remapToVirtual(0.5, 0, 1920, 0, 3840); got-0.25 > eps {
		t.Fatalf("left display center: %v", got)
	}
	// Right display (starts at 1920): its left edge maps to 0.5.
	if got := remapToVirtual(0, 1920, 1920, 0, 3840); got-0.5 > eps {
		t.Fatalf("right display left edge: %v", got)
	}
	// Lower display of a vertical stack (starts at 1080): top edge 0.5.
	if got := remapToVirtual(0, 0, 1080, 0, 2160); got-0.5 > eps {
		t.Fatalf("lower display top edge: %v", got)
	}
	// Zero virtual bounds (non-Windows, headless) must stay identity.
	if got := remapToVirtual(0.7, 1920, 1920, 0, 0); got-0.7 > eps {
		t.Fatalf("zero virtual bounds: %v", got)
	}
	// Negative origins: display at 0 when the desktop starts at -1920.
	if got := remapToVirtual(0, 0, 1920, -1920, 3840); got-0.5 > eps {
		t.Fatalf("display right of negative-origin primary: %v", got)
	}
}

func TestClampUnit(t *testing.T) {
	if clampUnit(-0.2) != 0 || clampUnit(1.4) != 1 || clampUnit(0.3) != 0.3 {
		t.Fatal("clampUnit out-of-range behavior")
	}
}

// --- in-package test doubles ---

type dispStubSource struct{}

func (dispStubSource) Frame() (image.Image, error) {
	img := image.NewRGBA(image.Rect(0, 0, 64, 32))
	for x := range 64 {
		for y := range 32 {
			img.Set(x, y, color.RGBA{R: uint8(x * 4), A: 255})
		}
	}
	return img, nil
}

// dispRecorder collects ctrl/answer envelopes (in-package recorder; the
// external package has its own).
type dispRecorder struct {
	mu      sync.Mutex
	answers []signaling.AnswerPayload
	ctrls   []signaling.CtrlPayload
}

func (r *dispRecorder) reply(typ string, payload any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch p := payload.(type) {
	case signaling.AnswerPayload:
		r.answers = append(r.answers, p)
	case signaling.CtrlPayload:
		r.ctrls = append(r.ctrls, p)
	}
	return nil
}

func (r *dispRecorder) lastCtrl() signaling.CtrlPayload {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.ctrls) == 0 {
		return signaling.CtrlPayload{}
	}
	return r.ctrls[len(r.ctrls)-1]
}

func (r *dispRecorder) ctrlCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.ctrls)
}

func dispManager(injected *[]input.Event) *Manager {
	var inj input.Injector = input.InjectorFunc(func(ev input.Event) error { return nil })
	if injected != nil {
		inj = input.InjectorFunc(func(ev input.Event) error {
			*injected = append(*injected, ev)
			return nil
		})
	}
	return NewManager(Config{
		Source:     dispStubSource{},
		Injector:   inj,
		FPS:        5,
		Quality:    20,
		AllowInput: true, // assisted consent: input events must inject
	})
}

const dispCtrl = "ctrl000000000000000000000000000f"

// --- switch-display handling over a live relay session ---

func TestSwitchDisplayNoopAndDenial(t *testing.T) {
	rec := &dispRecorder{}
	m := dispManager(nil)
	m.HandleOffer(dispCtrl, signaling.OfferPayload{Transport: signaling.TransportRelay},
		Sender{Reply: rec.reply})
	if m.active == nil {
		t.Fatal("relay session did not start")
	}
	defer m.Drop(dispCtrl)

	// No-op switch to the display already captured: echoed, source kept.
	m.HandleRelay(dispCtrl, signaling.RelayPayload{Text: `{"kind":"switch-display","display":0}`})
	if n := rec.ctrlCount(); n != 1 {
		t.Fatalf("noop switch: %d ctrl events, want 1", n)
	}
	if cp := rec.lastCtrl(); cp.Event != signaling.CtrlEventDisplay || cp.Display != 0 || cp.Reason != "" {
		t.Fatalf("noop switch echo: %+v", cp)
	}

	// Out-of-range switch: denied with the requested index; the display
	// under capture stays unchanged and the session stays alive.
	m.HandleRelay(dispCtrl, signaling.RelayPayload{Text: `{"kind":"switch-display","display":42}`})
	if n := rec.ctrlCount(); n != 2 {
		t.Fatalf("bad switch: %d ctrl events, want 2", n)
	}
	if cp := rec.lastCtrl(); cp.Event != signaling.CtrlEventDisplay || cp.Reason != "no-display" || cp.Display != 42 {
		t.Fatalf("bad switch denial: %+v", cp)
	}
	if idx := int(m.active.dispIdx.Load()); idx != 0 {
		t.Fatalf("display index changed on denial: %d", idx)
	}
}

// --- mouse input remap through a session ---

func TestMouseInputRemapped(t *testing.T) {
	var injected []input.Event
	m := dispManager(&injected)
	rec := &dispRecorder{}
	m.HandleOffer(dispCtrl, signaling.OfferPayload{Transport: signaling.TransportRelay},
		Sender{Reply: rec.reply})
	if m.active == nil {
		t.Fatal("relay session did not start")
	}
	defer m.Drop(dispCtrl)

	// Synthetic geometry: display is the top-right quarter (right half,
	// top half) of a 3840x2160 virtual desktop.
	m.active.geo.Store(&dispGeo{
		disp: image.Rect(1920, 0, 3840, 1080),
		virt: image.Rect(0, 0, 3840, 2160),
	})

	m.HandleRelay(dispCtrl, signaling.RelayPayload{Text: `{"kind":"mousemove","x":0,"y":0.5}`})
	m.HandleRelay(dispCtrl, signaling.RelayPayload{Text: `{"kind":"mousemove","x":1,"y":0.5}`})

	deadline := time.Now().Add(3 * time.Second)
	for len(injected) < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(injected) != 2 {
		t.Fatalf("%d injected events, want 2", len(injected))
	}
	// Display left edge → 0.5 of the virtual desktop; right edge → 1.
	// Display top half: center (0.5) → 0.25.
	if injected[0].X != 0.5 || injected[0].Y != 0.25 {
		t.Fatalf("remapped left edge: (%v,%v), want (0.5,0.25)", injected[0].X, injected[0].Y)
	}
	if injected[1].X != 1 || injected[1].Y != 0.25 {
		t.Fatalf("remapped right edge: (%v,%v), want (1,0.25)", injected[1].X, injected[1].Y)
	}
}

// --- answer carries the selector data ---

func TestAnswerCarriesDisplays(t *testing.T) {
	m := dispManager(nil)
	rec := &dispRecorder{}
	m.HandleOffer(dispCtrl, signaling.OfferPayload{Transport: signaling.TransportRelay},
		Sender{Reply: rec.reply})
	if m.active == nil {
		t.Fatal("relay session did not start")
	}
	defer m.Drop(dispCtrl)

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.answers) != 1 {
		t.Fatalf("%d answers, want 1", len(rec.answers))
	}
	ans := rec.answers[0]
	if ans.Display != 0 {
		t.Fatalf("answer display: %d, want 0", ans.Display)
	}
	if len(ans.Displays) == 0 {
		t.Skip("no enumerable displays on this machine")
	}
	if len(ans.Displays) == 1 && !ans.Displays[0].Primary {
		t.Fatalf("a lone display must be primary: %+v", ans.Displays)
	}
	if ans.Displays[0].W <= 0 || ans.Displays[0].H <= 0 {
		t.Fatalf("display bounds must be positive: %+v", ans.Displays[0])
	}
}

// --- offer with an out-of-range display is denied ---

func TestOfferBadDisplayDenied(t *testing.T) {
	m := dispManager(nil)
	rec := &dispRecorder{}
	m.HandleOffer(dispCtrl, signaling.OfferPayload{
		Transport: signaling.TransportRelay,
		Display:   42,
	}, Sender{Reply: rec.reply})
	if m.active != nil {
		t.Fatal("session must not start for a bad display")
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.ctrls) == 0 {
		t.Fatal("no denial ctrl event")
	}
	cp := rec.ctrls[0]
	if cp.Event != signaling.CtrlEventSessionDenied || cp.Reason != "no-display" || cp.Display != 42 {
		t.Fatalf("denial ctrl: %+v", cp)
	}
}
