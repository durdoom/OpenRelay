//go:build !windows

package capture

// NewSource returns the platform capture source for the primary
// display. Off Windows there is no Desktop Duplication; the
// GDI-equivalent ScreenSource is it.
func NewSource() Source { return ScreenSource{Display: primaryDisplayIndex()} }

// NewSourceFor returns the capture source for display index. An
// out-of-range index is an error — the caller denies the session.
func NewSourceFor(index int) (Source, error) {
	if _, ok := displayByIndex(index); !ok {
		return nil, ErrNoSuchDisplay
	}
	return ScreenSource{Display: index}, nil
}

// ErrNoSuchDisplay reports an out-of-range display index.
var ErrNoSuchDisplay = errNoDisplay{}

type errNoDisplay struct{}

func (errNoDisplay) Error() string { return "no such display" }
