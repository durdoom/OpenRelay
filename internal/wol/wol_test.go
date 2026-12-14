package wol

import (
	"bytes"
	"encoding/hex"
	"testing"
)

func TestNormalizeMAC(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"AA-BB-CC-DD-EE-FF", "aabbccddeeff", true},
		{"aa:bb:cc:dd:ee:ff", "aabbccddeeff", true},
		{"aabb.ccdd.eeff", "aabbccddeeff", true},
		{"aabbccddeeff", "aabbccddeeff", true},
		{"  AA:BB:CC:DD:EE:FF ", "aabbccddeeff", true},
		{"", "", false},
		{"aabbccddeef", "", false},       // 11 chars
		{"aabbccddeeff00", "", false},    // 14 chars
		{"aabbccddeefg", "", false},      // not hex
		{"zz:bb:cc:dd:ee:ff", "", false}, // not hex
	}
	for _, c := range cases {
		got, err := NormalizeMAC(c.in)
		if c.ok && (err != nil || got != c.want) {
			t.Fatalf("NormalizeMAC(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
		if !c.ok && err == nil {
			t.Fatalf("NormalizeMAC(%q) accepted, want error", c.in)
		}
	}
}

func TestValidMAC(t *testing.T) {
	if !ValidMAC("aa:bb:cc:dd:ee:ff") {
		t.Fatal("valid mac rejected")
	}
	if ValidMAC("nope") {
		t.Fatal("junk accepted")
	}
}

func TestBuildPacketGolden(t *testing.T) {
	packet, err := BuildPacket("aabbccddeeff")
	if err != nil {
		t.Fatal(err)
	}
	if len(packet) != 102 {
		t.Fatalf("packet length %d, want 102", len(packet))
	}
	// 6 sync bytes...
	for i := range 6 {
		if packet[i] != 0xFF {
			t.Fatalf("sync byte %d = %02x", i, packet[i])
		}
	}
	// ...then the MAC repeated 16 times.
	mac, _ := hex.DecodeString("aabbccddeeff")
	for i := range 16 {
		if !bytes.Equal(packet[6+i*6:12+i*6], mac) {
			t.Fatalf("repetition %d mismatch", i)
		}
	}
}

func TestBuildPacketRejectsShort(t *testing.T) {
	if _, err := BuildPacket("aabbcc"); err == nil {
		t.Fatal("short mac accepted")
	}
}

func TestSendAllRejectsBadMAC(t *testing.T) {
	if _, err := SendAll(t.Context(), "nope"); err == nil {
		t.Fatal("bad mac accepted")
	}
}
