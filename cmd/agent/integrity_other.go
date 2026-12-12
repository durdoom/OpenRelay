//go:build !windows

// Non-Windows stubs: integrity labels are a Windows UIPI concept.
package main

func integrityLevel() uint32 { return 0 }

func tokenElevated() bool { return false }
