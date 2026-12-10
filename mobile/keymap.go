package mobile

import (
	"strings"
	"unicode"
)

// keyText maps browser KeyboardEvent.code values (ADR-004) to the text
// the OpenRelay IME commits. Only base characters are available: the
// wire protocol carries the physical key code without modifier state,
// so letters commit lowercase and shifted/punctuation keys answer with
// a control-note (key-unsupported) until the controller-side text
// extension lands (ADR-006 §1 keydown-with-code-point).
func keyText(code string) (string, bool) {
	switch code {
	case "Space":
		return " ", true
	case "Enter", "NumpadEnter":
		return "\n", true
	}
	if r, ok := keyPrefixRune(code, "Key", 3); ok && unicode.IsLetter(r) {
		return string(unicode.ToLower(r)), true
	}
	if r, ok := keyPrefixRune(code, "Digit", 5); ok && r >= '0' && r <= '9' {
		return string(r), true
	}
	if r, ok := keyPrefixRune(code, "Numpad", 6); ok && r >= '0' && r <= '9' {
		return string(r), true
	}
	return "", false
}

// keyPrefixRune decodes "Prefix<X>" codes (e.g. "KeyA", "Digit3").
func keyPrefixRune(code, prefix string, minLen int) (rune, bool) {
	if len(code) != minLen+1 || !strings.HasPrefix(code, prefix) {
		return 0, false
	}
	return rune(code[minLen]), true
}
