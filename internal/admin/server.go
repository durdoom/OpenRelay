// Admin router (ADR-008): a separate listener, TOTP login with signed
// cookies, device management, and the audit tail. No coupling to the main
// router; auth middleware wraps every /api route except login.
package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"openrelay/internal/ratelimit"
	"openrelay/internal/store"
)

// Deps wires the admin plane.
type Deps struct {
	Store *store.Store
	Log   *slog.Logger
	// LoginLimit bounds login attempts per remote IP; nil = 5/min burst 5.
	LoginLimit *ratelimit.Limiter
}

// Server is the admin plane.
type Server struct {
	store  *store.Store
	log    *slog.Logger
	secret string // base32 TOTP secret; also the cookie HMAC key
	limit  *ratelimit.Limiter
}

// New resolves (or creates) the TOTP secret and returns the admin server.
// A fresh secret is audit-logged and its provisioning URI logged once;
// created reports whether this call generated it (callers print the QR
// enrollment sheet at that moment).
func New(ctx context.Context, d Deps) (*Server, bool, error) {
	if d.Store == nil {
		return nil, false, fmt.Errorf("admin requires a store")
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	s := &Server{store: d.Store, log: d.Log, limit: d.LoginLimit}
	if s.limit == nil {
		s.limit = ratelimit.New(5, 5, nil)
	}
	secret, err := d.Store.MetaGet(ctx, "admin_totp_secret")
	created := false
	if err != nil {
		secret, err = GenerateSecret()
		if err != nil {
			return nil, false, fmt.Errorf("totp secret: %w", err)
		}
		if err := d.Store.MetaSet(ctx, "admin_totp_secret", secret); err != nil {
			return nil, false, fmt.Errorf("persist totp secret: %w", err)
		}
		created = true
		d.Log.Warn("ADMIN TOTP SECRET CREATED вЂ” scan the enrollment QR printed above with your authenticator NOW; this line is logged once",
			"provisioning_uri", ProvisioningURI(secret, "OpenRelay", "admin"))
		s.audit(ctx, "server", "admin.secret_created", "")
	}
	s.secret = secret
	return s, created, nil
}

// URI returns the otpauth:// provisioning URI for the admin account.
func (s *Server) URI() string {
	return ProvisioningURI(s.secret, "OpenRelay", "admin")
}

// Handler builds the admin routes: the single-page UI under /admin/ and
// the JSON API under /admin/api/.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /admin/api/login", s.handleLogin)
	mux.HandleFunc("POST /admin/api/logout", s.auth(s.handleLogout))
	mux.HandleFunc("GET /admin/api/session", s.auth(s.handleSessionProbe))
	mux.HandleFunc("GET /admin/api/devices", s.auth(s.handleDevices))
	mux.HandleFunc("PATCH /admin/api/devices/{id}", s.auth(s.handlePatchDevice))
	mux.HandleFunc("POST /admin/api/devices/{id}/reset-key", s.auth(s.handleResetKey))
	mux.HandleFunc("GET /admin/api/audit", s.auth(s.handleAudit))
	mux.HandleFunc("/admin", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusMovedPermanently)
	})
	mux.HandleFunc("/admin/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/admin/api/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(uiHTML))
	})
	return mux
}

// auth wraps a handler with the signed-cookie check.
func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("or_admin")
		if err != nil || !ValidSessionCookie(s.secret, c.Value, time.Now()) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

// audit is best-effort (ADR-008): a failed write never blocks the action.
func (s *Server) audit(ctx context.Context, actor, action, details string) {
	if err := s.store.Audit(ctx, actor, action, details); err != nil {
		s.log.Warn("audit write failed", "action", action, "err", err)
	}
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	// Per-IP login budget before touching the TOTP machinery.
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if !s.limit.Allow(host) {
		w.Header().Set("Retry-After", "30")
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limited"})
		return
	}
	var body struct {
		Code     string `json:"code"`
		Remember bool   `json:"remember"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
		!VerifyCode(s.secret, body.Code, time.Now()) {
		s.audit(r.Context(), "admin-failed", "admin.login_failed", "bad TOTP code")
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid code"})
		return
	}
	ttl := SessionCookieTTL
	details := "totp ok"
	if body.Remember {
		ttl = TrustedCookieTTL
		details = "totp ok (trusted browser, 30d)"
	}
	val, err := NewSessionCookieTTL(s.secret, time.Now(), ttl)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cookie"})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "or_admin",
		Value:    val,
		Path:     "/admin",
		MaxAge:   int(ttl.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		// Secure only for TLS requests; loopback-HTTP logins must work.
		Secure: r.TLS != nil,
	})
	s.audit(r.Context(), "admin", "admin.login", details)
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: "or_admin", Value: "", Path: "/admin", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
	s.audit(r.Context(), "admin", "admin.logout", "")
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": false})
}

func (s *Server) handleSessionProbe(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": true})
}

// deviceRow is the full admin view of a device: everything the public
// /api/devices hides (key fingerprint, first/last seen).
type deviceRow struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Platform  string `json:"platform"`
	Mode      string `json:"mode"`
	KeyFP     string `json:"key_fingerprint,omitempty"`
	FirstSeen int64  `json:"first_seen"`
	LastSeen  int64  `json:"last_seen"`
}

func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	devices, err := s.store.ListDevices(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "list failed"})
		return
	}
	rows := make([]deviceRow, 0, len(devices))
	for _, d := range devices {
		rows = append(rows, deviceRow{
			ID: d.ID, Name: d.Name, Platform: d.Platform, Mode: d.Mode,
			KeyFP:     keyFingerprint(d.PublicKey),
			FirstSeen: d.FirstSeenAt.Unix(),
			LastSeen:  d.LastSeenAt.Unix(),
		})
	}
	writeJSON(w, http.StatusOK, rows)
}

func (s *Server) handlePatchDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Name *string `json:"name"`
		Mode *string `json:"mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || (body.Name == nil && body.Mode == nil) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "nothing to change"})
		return
	}
	if body.Mode != nil && *body.Mode != "managed" && *body.Mode != "assisted" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mode must be managed|assisted"})
		return
	}
	var changed []string
	if body.Name != nil {
		trimmed := strings.TrimSpace(*body.Name)
		if trimmed == "" || len(trimmed) > 64 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name length"})
			return
		}
		if err := s.store.RenameDevice(r.Context(), id, trimmed); err != nil {
			writeJSON(w, statusFor(err), map[string]string{"error": "rename failed"})
			return
		}
		changed = append(changed, "name="+trimmed)
	}
	if body.Mode != nil {
		if err := s.store.SetDeviceMode(r.Context(), id, *body.Mode); err != nil {
			writeJSON(w, statusFor(err), map[string]string{"error": "mode change failed"})
			return
		}
		changed = append(changed, "mode="+*body.Mode)
	}
	s.audit(r.Context(), "admin", "device.update", id+" "+strings.Join(changed, " "))
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleResetKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.store.ResetDeviceKey(r.Context(), id); err != nil {
		writeJSON(w, statusFor(err), map[string]string{"error": "reset failed"})
		return
	}
	s.audit(r.Context(), "admin", "device.key_reset", id)
	s.log.Warn("device key reset вЂ” the next connect re-runs first-use registration", "device", id)
	writeJSON(w, http.StatusOK, map[string]string{"status": "reset"})
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	list, err := s.store.ListAudit(r.Context(), limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "audit list failed"})
		return
	}
	if list == nil {
		list = []store.AuditEntry{}
	}
	writeJSON(w, http.StatusOK, list)
}

// keyFingerprint is sha256(pubkey)[:16] hex вЂ” the same derivation as the
// device id, so the operator can compare fingerprints at a glance.
func keyFingerprint(pub []byte) string {
	if len(pub) == 0 {
		return ""
	}
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:16])
}

func statusFor(err error) int {
	if err == store.ErrNotFound {
		return http.StatusNotFound
	}
	return http.StatusInternalServerError
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
