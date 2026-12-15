//go:build windows

package firewall

import (
	"errors"
	"strings"
	"testing"
)

// TestInstallSequence scripts netsh and covers the idempotent order:
// delete first (missing rule tolerated), then add; the add failure
// propagates with its output.
func TestInstallSequence(t *testing.T) {
	orig := run
	t.Cleanup(func() { run = orig })

	var calls [][]string
	run = func(args []string) (string, error) {
		calls = append(calls, args)
		if args[2] == "delete" {
			return "No rules match the specified criteria.", errors.New("exit status 1")
		}
		return "Ok.", nil
	}
	out, err := Install(8080)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if len(calls) != 2 || calls[0][2] != "delete" || calls[1][2] != "add" {
		t.Fatalf("call order: %v", calls)
	}
	if !strings.Contains(out, "Ok.") {
		t.Fatalf("output missing add result: %q", out)
	}

	// A failing add surfaces with its netsh output.
	run = func(args []string) (string, error) {
		if args[2] == "add" {
			return "The requested operation requires elevation.", errors.New("exit status 1")
		}
		return "", nil
	}
	out, err = Install(8080)
	if err == nil || !strings.Contains(err.Error(), "netsh add rule") {
		t.Fatalf("add failure not wrapped: %v", err)
	}
	if !strings.Contains(out, "elevation") {
		t.Fatalf("output lost: %q", out)
	}
}
