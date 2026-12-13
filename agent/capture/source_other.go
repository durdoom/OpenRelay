//go:build !windows

package capture

// NewSource returns the platform capture source. Off Windows there is
// no Desktop Duplication; the GDI-equivalent ScreenSource is it.
func NewSource() Source { return ScreenSource{} }
