package signaling

import (
	"context"
	"testing"
)

// TestHubHelloLogins checks the hub keeps a host's login-session
// snapshot from hello (session targeting) and hands it back per device:
// the admin plane exposes it, so it must round-trip through handshake —
// and it must not survive the connection (live-only state).
func TestHubHelloLogins(t *testing.T) {
	hub, _ := newTestHub(t)
	fc := newFakeConn()
	env := helloEnv(RoleHost, testHostID)
	var hp HelloPayload
	if err := DecodePayload(env, &hp); err != nil {
		t.Fatalf("decode own hello: %v", err)
	}
	hp.Sessions = []LoginSession{
		{ID: "console", User: "CORP\\alice", State: "active", Name: "Console"},
		{ID: "3", User: "CORP\\bob", State: "disconnected", Name: "RDP-Tcp#2"},
	}
	env.Payload = MustPayload(hp)
	fc.queueEnvelope(env)
	done := make(chan struct{})
	go func() {
		hub.HandleConn(context.Background(), fc)
		close(done)
	}()
	defer func() { _ = fc.Close() }()
	recvEnvelope(t, fc) // welcome
	waitFor(t, func() bool { return hub.lookup(testHostID) != nil })

	got := hub.DeviceLogins(testHostID)
	if len(got) != 2 {
		t.Fatalf("logins: want 2, got %d (%v)", len(got), got)
	}
	if got[0].ID != "console" || got[1].ID != "3" || got[1].User != "CORP\\bob" {
		t.Fatalf("logins content: %+v", got)
	}
	// The snapshot is a copy: mutating what the hub returned must not
	// touch the stored slice (the admin plane marshals it concurrently).
	got[0].User = "tampered"
	if hub.DeviceLogins(testHostID)[0].User != "CORP\\alice" {
		t.Fatalf("hub logins slice is not copied")
	}
	// Offline/unknown device: nothing.
	if hub.DeviceLogins("no-such-device") != nil {
		t.Fatalf("unknown device must have no logins")
	}

	// A second hello replaces the snapshot (reconnect-replaces, and the
	// fresh list wins): disconnect, reconnect with one session.
	_ = fc.Close()
	<-done
	waitFor(t, func() bool { return hub.lookup(testHostID) == nil })

	fc2 := newFakeConn()
	env2 := helloEnv(RoleHost, testHostID)
	var hp2 HelloPayload
	if err := DecodePayload(env2, &hp2); err != nil {
		t.Fatalf("decode hello 2: %v", err)
	}
	hp2.Sessions = []LoginSession{{ID: "console", User: "CORP\\alice"}}
	env2.Payload = MustPayload(hp2)
	fc2.queueEnvelope(env2)
	done2 := make(chan struct{})
	go func() {
		hub.HandleConn(context.Background(), fc2)
		close(done2)
	}()
	defer func() { _ = fc2.Close() }()
	recvEnvelope(t, fc2)
	waitFor(t, func() bool { return hub.lookup(testHostID) != nil })
	if got := hub.DeviceLogins(testHostID); len(got) != 1 || got[0].ID != "console" {
		t.Fatalf("stale sessions must be replaced: %+v", got)
	}
}
