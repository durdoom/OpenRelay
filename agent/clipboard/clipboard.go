// Package clipboard reads and writes the host text clipboard. The
// Windows implementation talks to user32/kernel32 via syscalls (no CGO,
// cross-build stays intact); other platforms report unsupported.
package clipboard

// Clipboard is the host text clipboard (ADR-004 §clipboard): the
// controller pastes text into the host and fetches it back on demand.
// Implementations must be safe for concurrent use by session reader
// goroutines.
type Clipboard interface {
	ReadText() (string, error)
	WriteText(text string) error
}

// MaxTextBytes bounds one clipboard payload: clipboard text rides in a
// single text envelope, and the hub caps envelopes at 1 MiB — stay well
// clear of it.
const MaxTextBytes = 512 * 1024
