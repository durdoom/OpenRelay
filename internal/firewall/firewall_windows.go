//go:build windows

package firewall

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// run is swappable so tests can script netsh without executing it.
var run = func(args []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "netsh", args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// Install (re)creates the inbound allow rule for the hub port. The
// delete-then-add pair keeps the operation idempotent: stale copies of
// the rule (a changed port left the old one behind) go away, and
// re-running an unchanged install converges to one rule. netsh needs an
// elevated process; its combined output comes back for the admin UI.
func Install(port int) (string, error) {
	if port <= 0 || port > 65535 {
		return "", fmt.Errorf("bad port %d", port)
	}
	// Missing rule: netsh exits non-zero with "No rules match the
	// specified criteria" — expected, not an error.
	delOut, _ := run(DeleteArgs(port))
	addOut, err := run(AddArgs(port))
	if err != nil {
		return addOut, fmt.Errorf("netsh add rule: %w", err)
	}
	return strings.TrimSpace(delOut + "\n" + addOut), nil
}
