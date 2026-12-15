//go:build !windows

package capture

// DeclareDPIAwareness is a no-op off Windows: desktop coordinates are
// physical pixels everywhere already (no DPI virtualization).
func DeclareDPIAwareness() {}
