//go:build !windows

package input

// NewInjector returns nil on platforms without an injector implementation
// (ADR-004 scope: Windows only today). Session code treats nil as "input
// control disabled".
func NewInjector() Injector { return nil }
