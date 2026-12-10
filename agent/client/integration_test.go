package client_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"openrelay/agent/client"
	"openrelay/agent/identity"
	"openrelay/internal/metrics"
	"openrelay/internal/signaling"
	"openrelay/internal/store"
)

// TestAgentRegistersWithServer runs the full M0 stack in-process: SQLite
// store → hub → HTTP/WS server → real agent client, and asserts the device
// registry records the agent and gauges drain on shutdown.
func TestAgentRegistersWithServer(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "srv.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	met := metrics.New()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := signaling.NewHub(st, met, log)

	r := chi.NewRouter()
	r.Get("/ws", func(w http.ResponseWriter, req *http.Request) {
		c, err := signaling.Upgrade(w, req)
		if err != nil {
			return
		}
		hub.HandleConn(req.Context(), c)
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"

	id, err := identity.LoadOrCreate(filepath.Join(dir, "agent-state"), "integration-host")
	if err != nil {
		t.Fatalf("identity: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ag := client.New(client.Options{ServerURL: wsURL, Identity: id, Platform: "linux", Log: log})
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx) }()

	// Wait until the server registry knows the device.
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := st.GetDevice(context.Background(), id.DeviceID)
		if err == nil {
			break
		}
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("get device: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("device was never registered server-side")
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("run did not stop after cancel")
	}

	// The connection is closed; the online gauge must drain to zero.
	gDeadline := time.Now().Add(3 * time.Second)
	for {
		if met.Snapshot().Connections.Hosts == 0 {
			break
		}
		if time.Now().After(gDeadline) {
			t.Fatal("host gauge did not drain to zero")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
