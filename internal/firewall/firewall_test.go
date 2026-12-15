package firewall

import (
	"strings"
	"testing"
)

// TestRuleArgs covers the netsh argument construction and the rule
// naming (port in the name: a port change must not leave the old rule
// open under a shared name).
func TestRuleArgs(t *testing.T) {
	add := strings.Join(AddArgs(8080), " ")
	if !strings.Contains(add, "name=OpenRelay Hub TCP 8080") ||
		!strings.Contains(add, "localport=8080") ||
		!strings.Contains(add, "dir=in") ||
		!strings.Contains(add, "action=allow") ||
		!strings.Contains(add, "protocol=TCP") ||
		!strings.Contains(add, "profile=any") {
		t.Fatalf("add args: %s", add)
	}
	del := strings.Join(DeleteArgs(8080), " ")
	if !strings.Contains(del, "delete rule") || !strings.Contains(del, "name=OpenRelay Hub TCP 8080") {
		t.Fatalf("delete args: %s", del)
	}
	if RuleName(9090) == RuleName(8080) {
		t.Fatal("rule names must differ per port")
	}
}

// TestPortFromAddr covers listen-address port extraction.
func TestPortFromAddr(t *testing.T) {
	for addr, want := range map[string]int{
		":8080":          8080,
		"127.0.0.1:9090": 9090,
		"0.0.0.0:443":    443,
		"[::1]:80":       80,
	} {
		got, err := PortFromAddr(addr)
		if err != nil || got != want {
			t.Fatalf("PortFromAddr(%q) = %d, %v (want %d, nil)", addr, got, err, want)
		}
	}
	for _, addr := range []string{"", "nope", ":notaport", ":0", ":70000"} {
		if _, err := PortFromAddr(addr); err == nil {
			t.Fatalf("PortFromAddr(%q) must fail", addr)
		}
	}
}
