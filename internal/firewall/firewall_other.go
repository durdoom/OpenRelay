//go:build !windows

package firewall

// Install answers ErrNotSupported on non-Windows builds.
func Install(port int) (string, error) {
	return "", ErrNotSupported
}
