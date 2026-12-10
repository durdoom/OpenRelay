// Package httpapi wires the HTTP surface: health, stats, the signaling
// upgrade endpoint, and the embedded web client with SPA fallback.
package httpapi

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"path"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"openrelay/internal/metrics"
	"openrelay/internal/signaling"
	"openrelay/internal/webui"
)

// Deps bundles the collaborators the HTTP layer needs.
type Deps struct {
	Hub     *signaling.Hub
	Metrics *metrics.Metrics
}

// NewRouter builds the root http.Handler.
func NewRouter(d Deps) http.Handler {
	r := chi.NewRouter()
	// RealIP middleware is intentionally absent: it mutates RemoteAddr from
	// client-controlled headers (GHSA-3fxj-6jh8-hvhx and friends). If the
	// deployment later sits behind a reverse proxy, add trusted-proxy-aware
	// middleware as a deliberate, documented decision.
	r.Use(middleware.RequestID, middleware.Recoverer)

	r.Get("/healthz", handleHealthz)
	r.Get("/stats", handleStats(d.Metrics))
	r.Get("/ws", handleWS(d.Hub))
	r.NotFound(handleWebUI())
	return r
}

func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func handleStats(m *metrics.Metrics) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if m == nil {
			http.Error(w, "stats unavailable", http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, http.StatusOK, m.Snapshot())
	}
}

func handleWS(hub *signaling.Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := signaling.Upgrade(w, r)
		if err != nil {
			return // Upgrade already wrote the HTTP error response
		}
		hub.HandleConn(r.Context(), c)
	}
}

// handleWebUI serves the embedded client, falling back to index.html for
// client-side routes.
func handleWebUI() http.HandlerFunc {
	files := http.FileServerFS(webui.FS())
	root := webui.FS()
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if p == "" {
			p = "index.html"
		}
		if _, err := fs.Stat(root, p); err != nil {
			r.URL.Path = "/" // SPA fallback
		}
		files.ServeHTTP(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
