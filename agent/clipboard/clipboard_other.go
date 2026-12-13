//go:build !windows

package clipboard

import "errors"

// Other returns an erroring Clipboard for platforms without a text
// clipboard implementation yet.
type Other struct{}

// New returns the platform clipboard.
func New() *Other { return &Other{} }

// ReadText is unsupported off Windows.
func (Other) ReadText() (string, error) {
	return "", errors.New("clipboard: unsupported on this platform")
}

// WriteText is unsupported off Windows.
func (Other) WriteText(string) error {
	return errors.New("clipboard: unsupported on this platform")
}
