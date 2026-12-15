//go:build windows

package capture

import "image"

// VirtualBounds returns the whole virtual desktop rectangle (all
// displays combined, including the dead space between/around them) in
// the same DPI-virtualized coordinates Displays uses. Absolute mouse
// injection with MOUSEEVENTF_VIRTUALDESK spans exactly this rectangle,
// so the session maps a display-relative fraction into it before
// dispatching events.
func VirtualBounds() image.Rectangle {
	x, _, _ := procGetSysMetrix.Call(76) // SM_XVIRTUALSCREEN
	y, _, _ := procGetSysMetrix.Call(77) // SM_YVIRTUALSCREEN
	w, _, _ := procGetSysMetrix.Call(78) // SM_CXVIRTUALSCREEN
	h, _, _ := procGetSysMetrix.Call(79) // SM_CYVIRTUALSCREEN
	if w == 0 || h == 0 {
		return image.Rectangle{}
	}
	return image.Rect(int(x), int(y), int(x)+int(w), int(y)+int(h))
}
