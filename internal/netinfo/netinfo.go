// Package netinfo reports host network facts the agent advertises at
// registration: the primary interface MAC for Wake-on-LAN (the hub
// broadcasts the magic packet to it on the hub's LAN).
package netinfo

import "net"

// PrimaryMAC returns the primary interface's MAC as 12 lowercase hex
// chars, "" when no hardware interface is found (containers, VMs without
// NICs). Preference: interfaces whose name looks physical (Ethernet,
// Wi-Fi) win over everything else; inside a group the lowest index wins,
// so the result is stable across runs.
func PrimaryMAC() string {
	ifc := pickInterface(mustInterfaces())
	if ifc == nil || len(ifc.HardwareAddr) == 0 {
		return ""
	}
	return hexMAC(ifc.HardwareAddr)
}

// LANIP returns the primary interface's first IPv4 address ("192.168.1.10")
// for URL advertisement; "" when none (the caller falls back to a
// loopback or configured domain).
func LANIP() string {
	ifc := pickInterface(mustInterfaces())
	if ifc == nil {
		return ""
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if ip4 := ipn.IP.To4(); ip4 != nil {
			return ip4.String()
		}
	}
	return ""
}

func mustInterfaces() []net.Interface {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	return ifaces
}

// pickInterface chooses the best WoL-capable interface from the list.
// Exported for tests; returns nil when nothing qualifies.
func pickInterface(ifaces []net.Interface) *net.Interface {
	best := -1
	score := -1
	for i := range ifaces {
		ifc := &ifaces[i]
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		if len(ifc.HardwareAddr) != 6 {
			continue
		}
		s := nameScore(ifc.Name)
		if s > score || (s == score && best == -1) {
			best = i
			score = s
		}
	}
	if best == -1 {
		return nil
	}
	return &ifaces[best]
}

// nameScore ranks interface names: virtual/tunnel adapters must be
// checked before physical names — "vEthernet" contains "ethernet".
func nameScore(name string) int {
	switch {
	case containsAny(name, "tun", "tap", "ppp", "vpn", "virtual", "vethernet", "wsl", "loopback", "docker", "vbox", "vmware", "hyper-v", "tailscale", "zerotier"):
		return 0
	case containsAny(name, "ethernet", "wi-fi", "wifi", "wlan", "eth"):
		return 2
	default:
		return 1
	}
}

func containsAny(s string, subs ...string) bool {
	// Case-insensitive substring check without strings import churn in
	// the hot path — this runs once at startup.
	s = toLower(s)
	for _, sub := range subs {
		if contains(s, sub) {
			return true
		}
	}
	return false
}

func toLower(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// hexMAC formats a hardware address as 12 lowercase hex chars.
func hexMAC(hw net.HardwareAddr) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 12)
	for i, b := range hw[:6] {
		out[i*2] = digits[b>>4]
		out[i*2+1] = digits[b&0x0f]
	}
	return string(out)
}
