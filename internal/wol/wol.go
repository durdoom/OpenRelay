// Package wol builds and delivers Wake-on-LAN magic packets
// (6×0xFF + 16×target MAC, AMD Magic Packet™ format). The hub sends
// them on its own LAN — the classic "wake the home PC from outside,
// then remote into it" flow, the hub being the home box.
package wol

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"strings"
)

// WakePort is the conventional WoL port (bio/9); some stacks listen on 7.
const WakePort = 9

// NormalizeMAC reduces any common MAC spelling (12 hex chars, or pairs
// separated by ':' '-' or '.') to lowercase 12 hex chars.
func NormalizeMAC(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	for _, sep := range []string{":", "-", "."} {
		s = strings.ReplaceAll(s, sep, "")
	}
	if len(s) != 12 {
		return "", fmt.Errorf("mac %q: want 12 hex chars", s)
	}
	if _, err := hex.DecodeString(s); err != nil {
		return "", fmt.Errorf("mac %q: not hex", s)
	}
	return s, nil
}

// ValidMAC reports whether s is a normalize-able MAC.
func ValidMAC(s string) bool {
	_, err := NormalizeMAC(s)
	return err == nil
}

// BuildPacket assembles the magic packet for a normalized MAC.
func BuildPacket(mac12 string) ([]byte, error) {
	mac, err := hex.DecodeString(mac12)
	if err != nil || len(mac) != 6 {
		return nil, fmt.Errorf("mac %q: want 6 raw bytes", mac12)
	}
	packet := make([]byte, 6+16*6)
	for i := range 6 {
		packet[i] = 0xFF
	}
	for i := range 16 {
		copy(packet[6+i*6:], mac)
	}
	return packet, nil
}

// Waker delivers one wake for a MAC, returning how many frames left the
// machine. Implementations must be safe for concurrent use.
type Waker func(ctx context.Context, mac string) (int, error)

// SendAll broadcasts the magic packet to every usable interface's
// directed broadcast address plus the limited broadcast 255.255.255.255,
// port 9. Best-effort per interface: one dead interface does not fail
// the wake; an error only means nothing could be sent at all.
func SendAll(ctx context.Context, mac string) (int, error) {
	norm, err := NormalizeMAC(mac)
	if err != nil {
		return 0, err
	}
	packet, err := BuildPacket(norm)
	if err != nil {
		return 0, err
	}
	addrs := broadcastAddrs()
	sent := 0
	var firstErr error
	for _, dst := range addrs {
		if ctx.Err() != nil {
			break
		}
		if err := send(dst, packet); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		sent++
	}
	if sent == 0 {
		if firstErr == nil {
			firstErr = fmt.Errorf("no broadcast interface available")
		}
		return 0, firstErr
	}
	return sent, nil
}

// send writes one UDP datagram.
func send(dst string, packet []byte) error {
	conn, err := net.Dial("udp", dst)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	_, err = conn.Write(packet)
	return err
}

// broadcastAddrs lists "ip:port" targets: every Up, non-loopback,
// multicast-capable interface's directed broadcast plus the limited one.
func broadcastAddrs() []string {
	const port = "9"
	out := []string{"255.255.255.255:" + port}
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	seen := map[string]bool{"255.255.255.255": true}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 ||
			ifc.Flags&net.FlagMulticast == 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipnet.IP.To4()
			if ip4 == nil {
				continue
			}
			bcast := make(net.IP, 4)
			for i := range 4 {
				bcast[i] = ip4[i] | ^ipnet.Mask[i]
			}
			s := bcast.String()
			if !seen[s] {
				seen[s] = true
				out = append(out, s+":"+port)
			}
		}
	}
	return out
}
