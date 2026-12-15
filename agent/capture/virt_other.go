//go:build !windows

package capture

import "image"

// VirtualBounds returns the union desktop rectangle on platforms with
// no virtual-desktop injection space. Mouse injection is Windows-only,
// so a zero rectangle (meaning "no translation") is always correct
// here.
func VirtualBounds() image.Rectangle { return image.Rectangle{} }
