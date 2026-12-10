//go:build !windows

// Package term is the non-Windows stub: the M4b terminal is ConPTY-only
// (ADR-009). The session treats a Start error as "unsupported" and
// answers the controller with an explicit error envelope.
package term

import "errors"

// ErrUnsupported is returned by Start on non-Windows builds.
var ErrUnsupported = errors.New("terminal unsupported on this platform")

// Terminal is never constructed outside Windows.
type Terminal struct{}

// Start always fails on non-Windows builds.
func Start(shell string, cols, rows uint16) (*Terminal, error) {
	return nil, ErrUnsupported
}

// Read is never reached.
func (t *Terminal) Read(b []byte) (int, error) { return 0, ErrUnsupported }

// Write is never reached.
func (t *Terminal) Write(b []byte) (int, error) { return 0, ErrUnsupported }

// Resize is never reached.
func (t *Terminal) Resize(cols, rows uint16) error { return ErrUnsupported }

// Done is never reached.
func (t *Terminal) Done() <-chan struct{} { return nil }

// ExitCode is never reached.
func (t *Terminal) ExitCode() int32 { return -1 }

// Close is a no-op.
func (t *Terminal) Close() error { return nil }
