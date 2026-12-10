//go:build windows

package audio

import (
	"testing"
	"time"
)

// TestLoopbackLive proves the COM chain end to end on a machine with a
// render endpoint: initialize, run ~1s of capture, read packets (they
// may be silence — what matters is GetBuffer/ReleaseBuffer succeed).
func TestLoopbackLive(t *testing.T) {
	c, err := StartLoopback()
	if err != nil {
		t.Skipf("no audio endpoint on this machine: %v", err)
	}
	defer c.Stop()

	var packets, bytes int
	deadline := time.Now().Add(1200 * time.Millisecond)
	for time.Now().Before(deadline) {
		pkt, err := c.ReadPacket()
		if err != nil {
			t.Fatalf("ReadPacket: %v", err)
		}
		if pkt != nil {
			packets++
			bytes += len(pkt)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Logf("packets=%d bytes=%d (silence is OK)", packets, bytes)
	if packets == 0 {
		t.Log("no packets in 1.2s — device idle; COM path still verified")
	}
}
