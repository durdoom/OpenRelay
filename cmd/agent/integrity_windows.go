//go:build windows

// Process integrity level of the current token, reported at startup so the
// field log shows whether SendInput can reach elevated windows (UIPI drops
// everything a medium-IL process injects into a high-IL target).
package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// integrityLevel returns the token's mandatory label RID: 8192 medium,
// 12288 high, 16384 system; 0 when it cannot be read.
func integrityLevel() uint32 {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		return 0
	}
	defer func() { _ = tok.Close() }()
	// GetTokenInformation writes the label struct AND the SID it points
	// to into one buffer; passing exactly sizeof(Tokenmandatorylabel)
	// always fails with ERROR_INSUFFICIENT_BUFFER (the SID needs room
	// after it), so allocate a generous block and reinterpret the head.
	buf := make([]byte, 64)
	var retLen uint32
	if err := windows.GetTokenInformation(
		tok, windows.TokenIntegrityLevel, &buf[0], uint32(len(buf)), &retLen,
	); err != nil {
		return 0
	}
	lbl := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&buf[0]))
	// The RID is the last (and only) subauthority of the label SID.
	return uint32(lbl.Label.Sid.SubAuthority(0))
}

func tokenElevated() bool { return integrityLevel() >= 12288 }
