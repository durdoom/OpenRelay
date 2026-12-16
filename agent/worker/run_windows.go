//go:build windows

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"log/slog"
	"net"
	"sync/atomic"
	"time"

	"github.com/Microsoft/go-winio"

	"openrelay/agent/capture"
	"openrelay/agent/input"
	"openrelay/internal/signaling"
)

// RunCaptureWorker is the helper entry (cmd/agent -capture-worker): it
// runs inside a foreign login session, connects back to its parent
// agent's pipe and serves one streaming session at a time. The helper
// owns capture + encode + input injection for its session; the parent
// owns signaling, WebRTC and policy. EOF on the pipe (parent gone, or
// session teardown) exits the process.
func RunCaptureWorker(parentPipe string, log *slog.Logger) error {
	if parentPipe == "" {
		return fmt.Errorf("-parent is required in capture-worker mode")
	}
	// The parent creates the pipe right before asking the service to
	// spawn us; a short connect retry rides out spawn scheduling.
	var c net.Conn
	var err error
	for i := 0; i < 100; i++ {
		c, err = winio.DialPipe(parentPipe, nil)
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("connect parent pipe %s: %w", parentPipe, err)
	}
	w := &helper{conn: c, log: log}
	defer func() { _ = w.conn.Close() }()
	return w.serve()
}

// cursorSource is the optional cursor position a capture source may
// expose (overlay cursor, same contract as the parent's switchSource).
type cursorSource interface {
	CursorPos() (float64, float64, bool)
}

type helper struct {
	conn net.Conn
	log  *slog.Logger

	wr *bufio.Writer
	// wmu serializes pipe writes: control messages from the serve loop,
	// frames from the stream loop. It also guards curDisplay/sw/enc.
	wmu chan struct{}

	// gen increments per started stream; a finishing loop may only clear
	// the stream state when its generation is still current (a replaced
	// loop often outlives its replacement's start).
	gen atomic.Int64

	// stream state (one active stream). curDisplay mirrors the streamed
	// display for the input remap; wmu also guards these fields (the
	// serve loop writes, the stream loop reads between ticks).
	curDisplay int
	sw         *switcher
	enc        *capture.Encoder
	quality    chan int
	tiles      chan bool
	wake       chan struct{}
}

// switcher is the worker-side display-switchable capture source.
type switcher struct {
	mu  chan struct{}
	src capture.Source
}

func (s *switcher) Frame() (image.Image, error) {
	<-s.mu
	src := s.src
	s.mu <- struct{}{}
	return src.Frame()
}

func (s *switcher) current() capture.Source {
	<-s.mu
	src := s.src
	s.mu <- struct{}{}
	return src
}

func newSwitcher(src capture.Source) *switcher {
	ch := make(chan struct{}, 1)
	ch <- struct{}{}
	return &switcher{mu: ch, src: src}
}

// serve runs the helper loop: announce ready, then serve control
// messages until the pipe dies.
func (w *helper) serve() error {
	w.wr = bufio.NewWriterSize(w.conn, 512*1024)
	w.wmu = make(chan struct{}, 1)
	w.quality = make(chan int, 8)
	w.tiles = make(chan bool, 8)
	w.wake = make(chan struct{}, 1)

	if err := w.sendReady(); err != nil {
		return err
	}
	w.log.Info("capture worker ready")

	var cancel context.CancelFunc // stops the active stream, nil when idle
	defer func() {
		if cancel != nil {
			cancel()
		}
	}()

	r := bufio.NewReaderSize(w.conn, 64*1024)
	for {
		typ, payload, err := ReadMsg(r)
		if err != nil {
			w.log.Info("parent pipe closed", "err", err)
			return nil // EOF is a normal exit
		}
		if typ != typeJSON {
			w.log.Warn("unexpected frame from parent", "bytes", len(payload))
			continue
		}
		kind := struct {
			Type string `json:"type"`
		}{}
		if err := json.Unmarshal(payload, &kind); err != nil {
			w.log.Warn("bad control message", "err", err)
			continue
		}
		switch kind.Type {
		case "start":
			var m StartMsg
			if err := json.Unmarshal(payload, &m); err != nil {
				w.log.Warn("bad start message", "err", err)
				continue
			}
			if cancel != nil {
				cancel() // replaced mid-stream: stop the old loop first
			}
			cancel = w.startStream(m)
		case MsgStop:
			if cancel != nil {
				cancel()
				cancel = nil
			}
			_ = w.sendSimpleMsg(MsgStopped, 0, "")
		case "policy":
			var m PolicyMsg
			if err := json.Unmarshal(payload, &m); err != nil {
				continue
			}
			if m.Quality != nil {
				select {
				case w.quality <- *m.Quality:
				default: // ladder racing: drop, the next update wins
				}
			}
			if m.Tiles != nil {
				select {
				case w.tiles <- *m.Tiles:
				default:
				}
			}
		case MsgKeyframe:
			if enc := w.currentEncoder(); enc != nil {
				enc.RequestKeyframe()
			}
		case MsgWake:
			select {
			case w.wake <- struct{}{}:
			default:
			}
		case "switch":
			var m SwitchMsg
			if err := json.Unmarshal(payload, &m); err != nil {
				continue
			}
			w.switchDisplay(m.Display)
		case "input":
			var m InputMsg
			if err := json.Unmarshal(payload, &m); err != nil {
				continue
			}
			w.inject([]byte(m.Raw))
		default:
			w.log.Warn("unknown control message", "type", kind.Type)
		}
	}
}

// sendReady announces the session's displays and virtual bounds.
func (w *helper) sendReady() error {
	ds := capture.Displays()
	displays := make([]signaling.DisplayInfo, 0, len(ds))
	for _, d := range ds {
		displays = append(displays, signaling.DisplayInfo{
			Index: d.Index, X: d.X, Y: d.Y, W: d.W, H: d.H, Primary: d.Primary,
		})
	}
	var virt *virtRect
	if v := capture.VirtualBounds(); v.Dx() > 0 && v.Dy() > 0 {
		virt = &virtRect{X: v.Min.X, Y: v.Min.Y, W: v.Dx(), H: v.Dy()}
	}
	return WriteMsg(w.wr, &ReadyMsg{Type: "ready", Displays: displays, Virt: virt})
}

// startStream builds the capture loop for one display and returns its
// cancel func. Frames go up the pipe with a per-frame header (timings,
// cursor); policy changes drain between ticks.
func (w *helper) startStream(m StartMsg) context.CancelFunc {
	ctx, cancel := context.WithCancel(context.Background())

	src, err := capture.NewSourceFor(m.Display)
	if err != nil {
		w.log.Warn("stream start failed", "display", m.Display, "err", err)
		cancel()
		return cancel
	}
	sw := newSwitcher(src)
	gen := w.gen.Add(1)
	w.wmu <- struct{}{}
	w.curDisplay = m.Display
	w.sw = sw
	w.enc = capture.NewEncoder(m.Quality)
	enc := w.enc
	enc.MaxWidth = m.MaxWidth
	enc.KeyframeInterval = 2 * m.FPS
	enc.KeyframeIntervalTime = 2 * time.Second
	enc.Tiles = m.Tiles
	<-w.wmu

	go func() {
		_ = capture.Loop(ctx, sw, m.FPS, enc, w.wake, func(jpeg []byte) {
			w.applyPolicy(enc)
			var cx, cy float64
			var cok bool
			if cs, ok := sw.current().(cursorSource); ok {
				cx, cy, cok = cs.CursorPos()
			}
			header := FrameHeader{
				CapMs: enc.LastCapMs, EncMs: enc.LastEncMs,
				CX: cx, CY: cy, CursorOK: cok,
			}
			hb, _ := json.Marshal(&header)
			w.wmu <- struct{}{}
			defer func() { <-w.wmu }()
			_ = w.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := WriteFrame(w.wr, hb, jpeg); err != nil {
				w.log.Warn("frame write failed", "err", err)
				cancel() // parent gone: end the stream, EOF ends the helper
			}
		})
		// Clear the stream state only if this generation is still the
		// active one (a replaced loop finishes after the new start).
		if w.gen.Load() == gen {
			w.wmu <- struct{}{}
			if w.gen.Load() == gen {
				w.sw = nil
				w.enc = nil
			}
			<-w.wmu
		}
	}()
	return cancel
}

// currentEncoder snapshots the active encoder (nil when idle).
func (w *helper) currentEncoder() *capture.Encoder {
	w.wmu <- struct{}{}
	enc := w.enc
	<-w.wmu
	return enc
}

// applyPolicy drains pending quality/tiles updates into the encoder —
// called from the loop goroutine between ticks, so plain field writes
// stay race-free.
func (w *helper) applyPolicy(enc *capture.Encoder) {
	for {
		select {
		case q := <-w.quality:
			if q >= 1 && q <= 100 {
				enc.Quality = q
			}
		case t := <-w.tiles:
			enc.Tiles = t
		default:
			return
		}
	}
}

// switchDisplay moves a running stream to another display and echoes.
func (w *helper) switchDisplay(display int) {
	w.wmu <- struct{}{}
	sw, enc, streaming := w.sw, w.enc, w.enc != nil
	<-w.wmu
	if !streaming {
		_ = w.sendSimpleMsg(MsgDisplayFail, display, "not-streaming")
		return
	}
	src, err := capture.NewSourceFor(display)
	if err != nil {
		_ = w.sendSimpleMsg(MsgDisplayFail, display, "no-display")
		return
	}
	<-sw.mu
	sw.src = src
	sw.mu <- struct{}{}
	w.wmu <- struct{}{}
	w.curDisplay = display
	<-w.wmu
	enc.RequestKeyframe() // new geometry: next frame is a full frame
	_ = w.sendSimpleMsg(MsgDisplayEcho, display, "")
}

// inject parses one forwarded controller event, remaps mouse moves into
// this session's virtual-desktop space and injects via SendInput. The
// injector is rebuilt per event: workers are transient, the cost is
// negligible and there is no state to keep.
func (w *helper) inject(raw []byte) {
	inj := input.NewInjector()
	if inj == nil {
		return
	}
	ev, err := input.ParseEvent(raw)
	if err != nil {
		w.log.Debug("bad forwarded event", "err", err)
		return
	}
	if ev.Kind == input.KindMouseMove {
		// Remap display fractions into the virtual-desktop space with
		// this session's own geometry (the parent cannot know it).
		w.wmu <- struct{}{}
		cur := w.curDisplay
		<-w.wmu
		var disp image.Rectangle
		found := false
		for _, d := range capture.Displays() {
			if d.Index == cur || (cur < 0 && d.Primary) {
				disp = d.Rect()
				found = true
				break
			}
		}
		if virt := capture.VirtualBounds(); found && virt.Dx() > 0 {
			ev.X = remap(ev.X, disp.Min.X, disp.Dx(), virt.Min.X, virt.Dx())
			ev.Y = remap(ev.Y, disp.Min.Y, disp.Dy(), virt.Min.Y, virt.Dy())
		}
	}
	if err := inj.Inject(ev); err != nil {
		_ = w.sendSimpleMsg(MsgInputFailed, 0, err.Error())
	}
}

func remap(n float64, dLo, dLen, vLo, vLen int) float64 {
	if vLen <= 0 || dLen <= 0 {
		return n
	}
	return (float64(dLo) + n*float64(dLen) - float64(vLo)) / float64(vLen)
}

// sendSimpleMsg writes a keyed control message to the parent.
func (w *helper) sendSimpleMsg(typ string, display int, errMsg string) error {
	w.wmu <- struct{}{}
	defer func() { <-w.wmu }()
	return WriteMsg(w.wr, &simpleMsg{Type: typ, Display: display, Err: errMsg})
}
