// Windows virtual-key mapping for browser KeyboardEvent.code values
// (ADR-004). KeyboardEvent.code is a physical key, which matches VK
// semantics on the common US layout.
package input

import "fmt"

// VK constants used by the mapping and the extended-key set.
const (
	vkBack      = 0x08
	vkTab       = 0x09
	vkReturn    = 0x0D
	vkPause     = 0x13
	vkCapital   = 0x14
	vkEscape    = 0x1B
	vkSpace     = 0x20
	vkPrior     = 0x21
	vkNext      = 0x22
	vkEnd       = 0x23
	vkHome      = 0x24
	vkLeft      = 0x25
	vkUp        = 0x26
	vkRight     = 0x27
	vkDown      = 0x28
	vkInsert    = 0x2D
	vkDelete    = 0x2E
	vkLWin      = 0x5B
	vkRWin      = 0x5C
	vkApps      = 0x5D
	vkNumpad0   = 0x60
	vkMultiply  = 0x6A
	vkAdd       = 0x6B
	vkSubtract  = 0x6D
	vkDecimal   = 0x6E
	vkDivide    = 0x6F
	vkF1        = 0x70
	vkNumlock   = 0x90
	vkScroll    = 0x91
	vkLShift    = 0xA0
	vkRShift    = 0xA1
	vkLControl  = 0xA2
	vkRControl  = 0xA3
	vkLMenu     = 0xA4
	vkRMenu     = 0xA5
	vkOemSemi   = 0xBA
	vkOemPlus   = 0xBB
	vkOemComma  = 0xBC
	vkOemMinus  = 0xBD
	vkOemPeriod = 0xBE
	vkOemQuest  = 0xBF
	vkOemTilde  = 0xC0
	vkOemOpenB  = 0xDB
	vkOemPipe   = 0xDC
	vkOemCloseB = 0xDD
	vkOemQuote  = 0xDE
)

// codeToVK maps KeyboardEvent.code → Windows VK.
var codeToVK = buildCodeToVK()

// extendedVK is the set of VKs that require KEYEVENTF_EXTENDEDKEY.
var extendedVK = map[uint16]bool{
	vkUp: true, vkDown: true, vkLeft: true, vkRight: true,
	vkHome: true, vkEnd: true, vkPrior: true, vkNext: true,
	vkInsert: true, vkDelete: true,
	vkRControl: true, vkRMenu: true,
	vkLWin: true, vkRWin: true, vkApps: true,
	vkDivide: true, vkNumlock: true,
}

func buildCodeToVK() map[string]uint16 {
	m := make(map[string]uint16, 120)
	add := func(code string, vk uint16) { m[code] = vk }

	for i := 0; i < 26; i++ {
		add(fmt.Sprintf("Key%c", 'A'+i), uint16(0x41+i))
	}
	for i := 0; i < 10; i++ {
		add(fmt.Sprintf("Digit%d", i), uint16(0x30+i))
		add(fmt.Sprintf("Numpad%d", i), uint16(vkNumpad0+i))
	}
	add("Enter", vkReturn)
	add("NumpadEnter", vkReturn)
	add("Backspace", vkBack)
	add("Tab", vkTab)
	add("Space", vkSpace)
	add("Escape", vkEscape)
	add("ArrowLeft", vkLeft)
	add("ArrowUp", vkUp)
	add("ArrowRight", vkRight)
	add("ArrowDown", vkDown)
	add("Home", vkHome)
	add("End", vkEnd)
	add("PageUp", vkPrior)
	add("PageDown", vkNext)
	add("Insert", vkInsert)
	add("Delete", vkDelete)
	add("ShiftLeft", vkLShift)
	add("ShiftRight", vkRShift)
	add("ControlLeft", vkLControl)
	add("ControlRight", vkRControl)
	add("AltLeft", vkLMenu)
	add("AltRight", vkRMenu)
	add("MetaLeft", vkLWin)
	add("MetaRight", vkRWin)
	add("ContextMenu", vkApps)
	add("CapsLock", vkCapital)
	add("NumLock", vkNumlock)
	add("ScrollLock", vkScroll)
	add("Pause", vkPause)
	add("NumpadMultiply", vkMultiply)
	add("NumpadAdd", vkAdd)
	add("NumpadSubtract", vkSubtract)
	add("NumpadDecimal", vkDecimal)
	add("NumpadDivide", vkDivide)
	for i := 0; i < 12; i++ {
		add(fmt.Sprintf("F%d", i+1), uint16(vkF1+i))
	}
	add("Semicolon", vkOemSemi)
	add("Equal", vkOemPlus)
	add("Comma", vkOemComma)
	add("Minus", vkOemMinus)
	add("Period", vkOemPeriod)
	add("Slash", vkOemQuest)
	add("Backquote", vkOemTilde)
	add("BracketLeft", vkOemOpenB)
	add("Backslash", vkOemPipe)
	add("BracketRight", vkOemCloseB)
	add("Quote", vkOemQuote)
	return m
}

// vkFor returns the Windows VK for a KeyboardEvent.code and whether the key
// needs the extended-key flag.
func vkFor(code string) (vk uint16, extended, ok bool) {
	vk, ok = codeToVK[code]
	return vk, extendedVK[vk], ok
}
