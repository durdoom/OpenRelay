package netinfo

import (
	"net"
	"testing"
)

func iface(name string, flags net.Flags, mac string) net.Interface {
	return net.Interface{
		Index:        1,
		Name:         name,
		HardwareAddr: net.HardwareAddr(mac),
		Flags:        flags,
	}
}

func TestPickInterfacePrefersPhysical(t *testing.T) {
	up := net.FlagUp | net.FlagMulticast
	ifaces := []net.Interface{
		iface("Loopback Pseudo-Interface 1", net.FlagUp, "\x01\x02\x03\x04\x05\x06"),
		iface("vEthernet (WSL)", up, "\x0a\x0b\x0c\x0d\x0e\x0f"),
		iface("Wi-Fi", up, "\xaa\xaa\xaa\xaa\xaa\xaa"),
		iface("Tailscale", up, "\xbb\xbb\xbb\xbb\xbb\xbb"),
		iface("Ethernet 2", up, "\xcc\xcc\xcc\xcc\xcc\xcc"),
	}
	got := pickInterface(ifaces)
	if got == nil || got.Name != "Wi-Fi" {
		// Wi-Fi and Ethernet 2 both score 2; the tie keeps the FIRST in
		// the group (lowest position here).
		t.Fatalf("picked %+v, want Wi-Fi (first physical)", got)
	}
}

func TestPickInterfaceSkipsDownAndLoopback(t *testing.T) {
	up := net.FlagUp | net.FlagMulticast
	ifaces := []net.Interface{
		iface("Ethernet", 0, "\x01\x02\x03\x04\x05\x06"), // down
		iface("lo", net.FlagUp|net.FlagLoopback, "\x0a\x0b\x0c\x0d\x0e\x0f"),
		iface("Ethernet 3", up, "\x11\x12\x13\x14\x15\x16"),
	}
	got := pickInterface(ifaces)
	if got == nil || got.Name != "Ethernet 3" {
		t.Fatalf("picked %+v, want Ethernet 3", got)
	}
}

func TestPickInterfaceSkipsNoMAC(t *testing.T) {
	up := net.FlagUp | net.FlagMulticast
	ifaces := []net.Interface{
		{Name: "Teredo", Flags: up}, // no hardware address
	}
	if got := pickInterface(ifaces); got != nil {
		t.Fatalf("picked %+v, want nil", got)
	}
}

func TestPrimaryMACShape(t *testing.T) {
	// On a live machine (tests run on the rig): either empty or 12 hex.
	mac := PrimaryMAC()
	if len(mac) == 0 {
		t.Skip("no hardware interface on this machine")
	}
	if len(mac) != 12 {
		t.Fatalf("PrimaryMAC = %q, want 12 chars", mac)
	}
}
