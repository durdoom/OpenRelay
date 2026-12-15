package signaling

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"
)

// waitSent drains the host connection until a preview request envelope
// arrives (the hub's request carries a fresh request id). The budget is
// generous: the full test suite saturates the box and scheduling can
// stall individual goroutines for seconds.
func waitSent(t *testing.T, host *fakeConn) *Envelope {
	t.Helper()
	for i := 0; i < 200; i++ {
		select {
		case env := <-host.out:
			if env.Type == TypePreview {
				return env
			}
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatal("no preview request reached the host")
	return nil
}

// TestHubPreviewRoundTrip covers the admin thumbnail RPC: the hub sends
// an empty preview envelope with a request id to the host, the host's
// answer (correlated by "to") comes back as decoded JPEG bytes, and the
// pending slot frees for the next request.
func TestHubPreviewRoundTrip(t *testing.T) {
	hub, _ := newTestHub(t)
	host, ctrl := registerPair(t, hub)
	defer func() { _ = host.Close(); _ = ctrl.Close() }()

	type res struct {
		jpeg []byte
		err  error
	}
	done := make(chan res, 1)
	go func() {
		jpeg, err := hub.Preview(testHostID, 3*time.Second)
		done <- res{jpeg, err}
	}()

	sent := waitSent(t, host)
	if sent.ID == "" {
		t.Fatal("preview request carries no id")
	}

	// The agent answers: base64 JPEG referencing the request id.
	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10}
	payload, _ := json.Marshal(PreviewPayload{Data: base64.StdEncoding.EncodeToString(jpeg)})
	host.feed <- &Message{Env: &Envelope{V: ProtoVersion, Type: TypePreview, To: sent.ID, Payload: payload}}

	r := <-done
	if r.err != nil {
		t.Fatalf("Preview error: %v", r.err)
	}
	if !bytes.Equal(r.jpeg, jpeg) {
		t.Fatalf("round trip bytes: %v", r.jpeg)
	}

	// The slot freed: a second request proceeds (and times out — no
	// answer this time — proving no deadlock from the previous one).
	if _, err := hub.Preview(testHostID, 80*time.Millisecond); err != ErrPreviewTimedOut {
		t.Fatalf("second preview: %v", err)
	}
}

// TestHubPreviewErrors covers offline, busy and error-answer paths.
func TestHubPreviewErrors(t *testing.T) {
	hub, _ := newTestHub(t)
	host, ctrl := registerPair(t, hub)
	defer func() { _ = host.Close(); _ = ctrl.Close() }()

	if _, err := hub.Preview("nope", time.Second); err != ErrHostOffline {
		t.Fatalf("offline: %v", err)
	}

	// Occupy the slot: a second request must refuse as busy.
	hub.mu.Lock()
	hub.previews["fake-req"] = &pendingPreview{host: testHostID, ch: make(chan previewResult, 1)}
	hub.mu.Unlock()
	if _, err := hub.Preview(testHostID, time.Second); err != ErrPreviewBusy {
		t.Fatalf("busy: %v", err)
	}
	hub.mu.Lock()
	delete(hub.previews, "fake-req")
	hub.mu.Unlock()

	// An error answer surfaces as the Preview error.
	done := make(chan error, 1)
	go func() {
		_, err := hub.Preview(testHostID, 3*time.Second)
		done <- err
	}()
	sent := waitSent(t, host)
	payload, _ := json.Marshal(PreviewPayload{Error: "previews disabled"})
	host.feed <- &Message{Env: &Envelope{V: ProtoVersion, Type: TypePreview, To: sent.ID, Payload: payload}}
	if err := <-done; err == nil || err.Error() != "previews disabled" {
		t.Fatalf("error answer: %v", err)
	}
}

// TestHubPreviewTimeoutAndDisconnect covers the two failure paths: no
// answer inside the wait, and the host dropping mid-request.
func TestHubPreviewTimeoutAndDisconnect(t *testing.T) {
	hub, _ := newTestHub(t)
	host, ctrl := registerPair(t, hub)
	defer func() { _ = ctrl.Close() }()

	// Timeout releases the slot. The request itself still lands in the
	// conn buffer — consume it so the disconnect phase correlates
	// against the fresh request only.
	if _, err := hub.Preview(testHostID, 80*time.Millisecond); err != ErrPreviewTimedOut {
		t.Fatalf("timeout: %v", err)
	}
	_ = waitSent(t, host)
	hub.mu.RLock()
	pending := hub.previews[testHostID] != nil
	hub.mu.RUnlock()
	if pending {
		t.Fatal("timed-out slot not released")
	}

	// Disconnect fails the pending request at once.
	done := make(chan error, 1)
	go func() {
		_, err := hub.Preview(testHostID, 5*time.Second)
		done <- err
	}()
	_ = waitSent(t, host)
	_ = host.Close()
	select {
	case err := <-done:
		if err != ErrHostOffline {
			t.Fatalf("disconnect error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("disconnect did not unblock Preview")
	}
}
