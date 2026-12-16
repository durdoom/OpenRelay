//go:build !windows

package worker

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"time"

	"openrelay/internal/signaling"
)

// Non-Windows stub: session targeting is a Windows feature (WTS
// sessions); the types exist so the parent-side interfaces compile.

// ErrUnsupported marks every helper operation on non-Windows hosts.
var ErrUnsupported = errors.New("capture helpers are Windows-only")

// Helper is never constructed off Windows; NewHelper returns nil.
type Helper struct{}

func NewHelper(net.Conn, *slog.Logger) *Helper { return nil }

func (h *Helper) Handshake(context.Context) error                     { return ErrUnsupported }
func (h *Helper) Displays() []signaling.DisplayInfo                   { return nil }
func (h *Helper) VirtBounds() (int, int, int, int, bool)              { return 0, 0, 0, 0, false }
func (h *Helper) Start(StartMsg) error                                { return ErrUnsupported }
func (h *Helper) StopSync()                                           {}
func (h *Helper) Keyframe()                                           {}
func (h *Helper) Wake()                                               {}
func (h *Helper) Policy(*int, *bool)                                  {}
func (h *Helper) InputRaw([]byte) error                               { return ErrUnsupported }
func (h *Helper) Switch(int) error                                    { return ErrUnsupported }
func (h *Helper) Pump(func([]byte, FrameHeader), func(CtrlMsg)) error { return ErrUnsupported }
func (h *Helper) Close()                                              {}

// RunCaptureWorker is not available off Windows.
func RunCaptureWorker(string, *slog.Logger) error { return ErrUnsupported }

// Silence the unused-import set the stub keeps for signature parity.
var (
	_ = time.Second
)
