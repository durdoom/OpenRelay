// Package firewall installs the Windows Firewall inbound rule that
// opens the hub port (roadmap, size S): a fresh self-hosted hub is
// unreachable otherwise, and the failure looks like "agent won't
// connect". One idempotent rule, installed either by the one-shot
// -install-firewall server flag or from the admin panel; netsh does
// the work, so the calling process must run elevated.
package firewall

import (
	"errors"
	"fmt"
	"net"
	"strconv"
)

// RuleName is the firewall rule for one hub port. The port is part of
// the name so a port change installs a fresh rule instead of silently
// keeping the old one open.
func RuleName(port int) string {
	return fmt.Sprintf("OpenRelay Hub TCP %d", port)
}

// AddArgs is the netsh argument list that (re)creates the rule.
func AddArgs(port int) []string {
	return []string{
		"advfirewall", "firewall", "add", "rule",
		"name=" + RuleName(port),
		"dir=in", "action=allow", "protocol=TCP",
		fmt.Sprintf("localport=%d", port),
		"profile=any",
	}
}

// DeleteArgs is the netsh argument list that removes a previous rule
// for the same port; netsh exits non-zero when none exists and the
// caller tolerates that.
func DeleteArgs(port int) []string {
	return []string{
		"advfirewall", "firewall", "delete", "rule",
		"name=" + RuleName(port),
	}
}

// PortFromAddr extracts the TCP port from a listen address ("host:port"
// or ":port").
func PortFromAddr(addr string) (int, error) {
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return 0, fmt.Errorf("listen address %q: %w", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return 0, fmt.Errorf("listen address %q: bad port %q", addr, portStr)
	}
	return port, nil
}

// ErrNotSupported answers Install on non-Windows builds: there is no
// system firewall API netsh could drive.
var ErrNotSupported = errors.New("firewall rules are a Windows-only concept")
