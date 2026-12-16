//go:build !windows

package session

import (
	"fmt"

	"openrelay/internal/signaling"
)

// Non-Windows hosts have a single implicit console session; the login
// enumeration stays empty and foreign-session offers are denied (the
// console fast path never reaches this file's Windows logic).

// LoginSessions returns nothing: a Linux/Mac host advertises no login
// sessions and the controller's picker is not rendered for it.
func LoginSessions() []signaling.LoginSession { return nil }

// ResolveSession accepts only the default view ("console" / empty) and
// reports it as the local session; any explicit id is a denial.
func ResolveSession(requested string) (uint32, bool, error) {
	if requested == "" || requested == "console" {
		return 0, true, nil
	}
	return 0, false, fmt.Errorf("session %q: login sessions are a Windows concept", requested)
}
