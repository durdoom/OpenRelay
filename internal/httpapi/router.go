// Package httpapi wires the HTTP surface: health, stats, the signaling
// upgrade endpoint, and the embedded web client with SPA fallback.
package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"openrelay/internal/metrics"
	"openrelay/internal/ratelimit"
	"openrelay/internal/signaling"
	"openrelay/internal/store"
	"openrelay/internal/webui"
)

// DeviceRegistry lists known devices; the store implements it.
type DeviceRegistry interface {
	ListDevices(ctx context.Context) ([]store.Device, error)
}

// ControllerAuth is what the controller access endpoint needs (ADR-012):
// TOTP verification and token issuance from the admin plane's secret.
// Implemented by *admin.Server.
type ControllerAuth interface {
	VerifyLoginCode(code string) bool
	IssueControllerToken() (string, error)
}

// Authorize reports whether the request may read the controller API
// (device list, server stats): a valid controller token or an admin
// session cookie (ADR-015). Implemented by *admin.Server. When nil the
// endpoints fail closed — nothing is visible without a deployment that
// can authorize.
type Authorize interface {
	Authorize(r *http.Request) bool
}

// Deps bundles the collaborators the HTTP layer needs.
type Deps struct {
	Hub      *signaling.Hub
	Metrics  *metrics.Metrics
	Registry DeviceRegistry
	// ControllerAuth, when nil, /api/controller-auth responds 503 (the
	// deployment has no admin secret — unit tests).
	ControllerAuth ControllerAuth
	// Authorize, when nil, /api/devices and /stats respond 401 (fail
	// closed: the deployment has no way to authorize readers).
	Authorize Authorize
	// ControllerAuthLimit bounds controller-auth attempts per remote IP;
	// nil = 5/min burst 5 (the admin-login budget).
	ControllerAuthLimit *ratelimit.Limiter
	// WSLimit, when non-nil, bounds /ws attempts per remote IP (ADR-007).
	WSLimit *ratelimit.Limiter
	// Dist carries the embedded agent artifacts served at /dl/...
	// (internal/dist); nil or empty means the endpoints respond 404.
	Dist fs.FS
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
	r.Get("/stats", gate(d.Authorize, handleStats(d.Metrics)))
	r.Get("/api/devices", gate(d.Authorize, handleDevices(d.Registry, d.Hub)))
	r.Post("/api/controller-auth", handleControllerAuth(d.ControllerAuth, d.ControllerAuthLimit))
	r.Get("/install.ps1", handleInstallScript())
	r.Get("/dl", handleDistroIndex(d.Dist))
	r.Get("/dl/manifest.json", handleDistroManifest(d.Dist))
	r.Get("/dl/{name}", handleDistroFile(d.Dist))
	r.With(wsRateLimit(d.WSLimit)).Get("/ws", handleWS(d.Hub))
	r.NotFound(handleWebUI())
	return r
}

// wsRateLimit guards the WS endpoint: one token per request per remote
// IP, 429 with Retry-After when the bucket is empty (ADR-007). The key
// is the socket address only — X-Forwarded-For would be attacker-controlled.
func wsRateLimit(l *ratelimit.Limiter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if l == nil {
				next.ServeHTTP(w, r)
				return
			}
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil {
				host = r.RemoteAddr
			}
			if !l.Allow(host) {
				w.Header().Set("Retry-After", "10")
				http.Error(w, "rate limited", http.StatusTooManyRequests)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// deviceView is the JSON shape of /api/devices entries. Only aggregate,
// non-sensitive fields leave the server: no groups, no tokens, no
// addressing — plus the login-session list the session picker renders
// (user names are public within the controller plane by design).
type deviceView struct {
	ID       string                   `json:"id"`
	Name     string                   `json:"name"`
	Platform string                   `json:"platform"`
	Mode     string                   `json:"mode"`
	Online   bool                     `json:"online"`
	Logins   []signaling.LoginSession `json:"logins,omitempty"`
}

func handleDevices(reg DeviceRegistry, hub *signaling.Hub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if reg == nil {
			http.Error(w, "registry unavailable", http.StatusServiceUnavailable)
			return
		}
		devices, err := reg.ListDevices(r.Context())
		if err != nil {
			http.Error(w, "list devices failed", http.StatusInternalServerError)
			return
		}
		view := make([]deviceView, 0, len(devices))
		for _, d := range devices {
			online := false
			var logins []signaling.LoginSession
			if hub != nil {
				online = hub.IsOnline(d.ID)
				logins = hub.DeviceLogins(d.ID)
			}
			view = append(view, deviceView{
				ID:       d.ID,
				Name:     d.Name,
				Platform: d.Platform,
				Mode:     d.Mode,
				Online:   online,
				Logins:   logins,
			})
		}
		writeJSON(w, http.StatusOK, view)
	}
}

// gate fails closed: the controller API (device list, stats) stays
// invisible to anyone the admin plane cannot authorize (ADR-015 —
// nothing is readable without a session or a view token).
func gate(a Authorize, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a == nil || !a.Authorize(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="controller"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// handleControllerAuth exchanges one admin TOTP code for a controller
// access token (ADR-012): the second factor gates view sessions instead
// of a per-device password — one code per browser, then a month of
// token-gated hellos. Per-IP budget like the admin login: the 6-digit
// space stays hopeless at 5 tries per minute.
func handleControllerAuth(ca ControllerAuth, limit *ratelimit.Limiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ca == nil {
			http.Error(w, "controller auth unavailable", http.StatusServiceUnavailable)
			return
		}
		if limit == nil {
			limit = ratelimit.New(5, 5, nil)
		}
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		if !limit.Allow(host) {
			w.Header().Set("Retry-After", "10")
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		var body struct {
			Code string `json:"code"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
			return
		}
		if !ca.VerifyLoginCode(body.Code) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "bad code"})
			return
		}
		token, err := ca.IssueControllerToken()
		if err != nil {
			http.Error(w, "token issue failed", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"token": token, "ttl_days": 30})
	}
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

// distNameRe admits only the exact artifact shapes gen-dist produces,
// so the URL parameter can never traverse out of the embedded FS.
var distNameRe = regexp.MustCompile(`^openrelay-agent-(windows|linux|darwin)-(amd64|arm64)(\.exe)?$`)

// handleDistroIndex lists the agents embedded in this server build —
// the admin deploy dialog and curl users discover the URLs here.
func handleDistroIndex(root fs.FS) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if root == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no agents embedded in this server build"})
			return
		}
		ents, err := fs.ReadDir(root, ".")
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no agents embedded in this server build"})
			return
		}
		names := make([]string, 0, len(ents))
		for _, e := range ents {
			if !e.IsDir() && distNameRe.MatchString(e.Name()) {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		writeJSON(w, http.StatusOK, map[string][]string{"agents": names})
	}
}

// handleDistroManifest serves the gen-dist manifest (stamped version +
// per-file sha256) the agents poll for auto-update (ADR-011). no-cache:
// a rebuild must always be visible to the next poll.
func handleDistroManifest(root fs.FS) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if root == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no agents embedded in this server build"})
			return
		}
		f, err := root.Open("manifest.json")
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{
				"error": "no manifest in this build; run go run ./cmd/gen-dist before building the server",
			})
			return
		}
		defer func() { _ = f.Close() }()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.Copy(w, f)
	}
}

// handleDistroFile streams one embedded agent binary. Unauthenticated by
// design: the artifacts are the same public binaries goreleaser ships,
// and enrolling hosts fetch them before they have any identity.
func handleDistroFile(root fs.FS) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := chi.URLParam(r, "name")
		if root == nil || !distNameRe.MatchString(name) {
			http.NotFound(w, r)
			return
		}
		f, err := root.Open(name)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{
				"error": "no embedded agent " + name + " in this build; run go run ./cmd/gen-dist before building the server",
			})
			return
		}
		defer func() { _ = f.Close() }()
		info, err := f.Stat()
		if err != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
		_, _ = io.Copy(w, f)
	}
}

// handleWebUI serves the embedded client, falling back to index.html for
// client-side routes. index.html is no-cache (it references hashed
// assets, so a reload always picks up a new build after a server
// upgrade); the hashed assets themselves cache forever.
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
			w.Header().Set("Cache-Control", "no-cache")
		} else if strings.HasPrefix(p, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		files.ServeHTTP(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
