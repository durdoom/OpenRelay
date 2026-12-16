// Admin router (ADR-008): a separate listener, TOTP login with signed
// cookies, device management, and the audit tail. No coupling to the main
// router; auth middleware wraps every /api route except login.
package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/skip2/go-qrcode"

	"openrelay/internal/httpapi"
	"openrelay/internal/ratelimit"
	"openrelay/internal/remotedeploy"
	"openrelay/internal/signaling"
	"openrelay/internal/store"
	"openrelay/internal/wol"
)

// adminNameRe bounds the admin username chosen at setup.
var adminNameRe = regexp.MustCompile(`^[a-zA-Z0-9_.-]{3,32}$`)

// HubView is what the admin plane needs from the signaling hub: online
// flags for the devices table, kicks for the revocation and session
// flows, the live session view, and the controller count for the
// overview line.
type HubView interface {
	IsOnline(id string) bool
	KickDevice(id string) bool
	KickSession(id string) bool
	DeviceSession(id string) (signaling.SessionInfo, bool)
	DeviceLogins(id string) []signaling.LoginSession
	OnlineControllers() int
	// Preview asks the device for one thumbnail JPEG (device-list
	// previews) and waits for the answer; errors mean offline, busy
	// or timeout.
	Preview(id string, wait time.Duration) ([]byte, error)
}

// Deps wires the admin plane.
type Deps struct {
	Store *store.Store
	Log   *slog.Logger
	// LoginLimit bounds login attempts per remote IP; nil = 5/min burst 5.
	LoginLimit *ratelimit.Limiter
	// Hub, when non-nil, adds the Online column, the kick action, and the
	// controller count; every call must tolerate a nil receiver.
	Hub HubView
	// Wake, when non-nil, delivers Wake-on-LAN magic packets; nil falls
	// back to the default LAN broadcast (internal/wol.SendAll).
	Wake wol.Waker
	// RemoteDeploy installs the agent on a remote Windows host over
	// WinRM (ADR-014); nil = the default deployer (WinRM + WMI
	// bootstrap). Tests inject a fake through the Deployer interface.
	RemoteDeploy Deployer
	// HubURL is the MAIN listener's URL (scheme://host[:port]) as the
	// TARGET sees it — LAN IP or domain, never localhost. Empty disables
	// remote deploy (the endpoint responds 503).
	HubURL string
	// Firewall installs the hub-port rule (device list ops); nil or a
	// zero HubPort disables the endpoint (503).
	Firewall func(port int) (string, error)
	// HubPort is the main listener's TCP port the firewall rule opens.
	HubPort int
}

// Deployer runs one remote agent install (ADR-014). Implemented by
// *remotedeploy.Deployer; faked in tests.
type Deployer interface {
	Deploy(p remotedeploy.Params) []remotedeploy.Step
}

// Server is the admin plane.
type Server struct {
	store  *store.Store
	log    *slog.Logger
	secret string // base32 TOTP secret; also the cookie HMAC key
	limit  *ratelimit.Limiter
	hub    HubView
	wake   wol.Waker
	deploy Deployer
	hubURL string
	// firewall + hubPort power the hub-port rule installer: nil/0
	// disables the endpoint.
	firewall func(port int) (string, error)
	hubPort  int

	// mu guards user and secret: the first-run setup swaps both when
	// the account is confirmed, and every auth check reads them.
	mu   sync.RWMutex
	user *store.AdminUser // nil until the first-run setup creates it

	// mode at startup: "setup" (fresh data dir — the web wizard must
	// run), "legacy" (pre-account data dir: code-only login keeps
	// working), "password" (an admin account exists).
	mode string
}

// Mode reports the startup auth mode: "setup", "legacy" or "password".
func (s *Server) Mode() string { return s.mode }

// authMode is the login-protocol variant in force.
func (s *Server) authMode() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.user != nil {
		return "password"
	}
	if s.secret != "" {
		return "legacy"
	}
	return "setup"
}

// signingKey returns the current cookie/token HMAC key ("" in setup
// mode: nothing signs until an admin exists).
func (s *Server) signingKey() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.secret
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
	s := &Server{store: d.Store, log: d.Log, limit: d.LoginLimit, hub: d.Hub, wake: d.Wake, deploy: d.RemoteDeploy, hubURL: d.HubURL, firewall: d.Firewall, hubPort: d.HubPort}
	if s.wake == nil {
		s.wake = wol.SendAll
	}
	if s.deploy == nil {
		s.deploy = remotedeploy.New()
	}
	if s.limit == nil {
		s.limit = ratelimit.New(5, 5, nil)
	}
	// An existing admin account is authoritative.
	u, err := d.Store.AdminAccount(ctx)
	switch {
	case err == nil:
		s.user = u
		if u.TOTPOn {
			s.secret = u.TOTPSecret
			s.mode = "password"
		} else {
			// Enrollment interrupted mid-wizard: the setup flow resumes
			// at the QR step; nothing signs until it completes.
			s.mode = "setup"
		}
		return s, false, nil
	case !errors.Is(err, store.ErrNotFound):
		return nil, false, fmt.Errorf("admin account: %w", err)
	}
	// Pre-account deployments keep their meta TOTP secret (cookie HMAC
	// key + controller-token key). Created only by OLD versions — this
	// build never generates it, so created=true means an old data dir.
	secret, err := d.Store.MetaGet(ctx, "admin_totp_secret")
	created := false
	if err == nil {
		s.secret = secret
		s.mode = "legacy"
		return s, false, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, false, fmt.Errorf("totp secret: %w", err)
	}
	s.mode = "setup"
	d.Log.Warn("ADMIN SETUP REQUIRED - open /admin/ in the browser and create the admin account (login, password, authenticator)")
	return s, created, nil
}

// URI returns the otpauth:// provisioning URI for the ACTIVE TOTP
// secret (the admin account's, or the legacy meta secret).
func (s *Server) URI() string {
	return ProvisioningURI(s.signingKey(), "OpenRelay", s.adminLabel())
}

// adminLabel is the account name in the provisioning URI: the admin
// username once an account exists, "admin" otherwise.
func (s *Server) adminLabel() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.user != nil {
		return s.user.Username
	}
	return "admin"
}

// VerifyLoginCode checks a TOTP code against the ACTIVE secret (the
// controller-auth endpoint on the main listener reuses it: the same
// second factor gates the admin plane and view access).
func (s *Server) VerifyLoginCode(code string) bool {
	return VerifyCode(s.signingKey(), code, time.Now())
}

// IssueControllerToken mints a controller access token (view sessions):
// HMAC-signed with the admin secret, 30-day lifetime. Fails in setup
// mode — nothing signs before the admin exists.
func (s *Server) IssueControllerToken() (string, error) {
	key := s.signingKey()
	if key == "" {
		return "", fmt.Errorf("admin setup incomplete")
	}
	return NewControllerToken(key, time.Now())
}

// ValidControllerToken reports whether a controller hello token
// authenticates (false in setup mode).
func (s *Server) ValidControllerToken(token string) bool {
	key := s.signingKey()
	if key == "" {
		return false
	}
	return ValidControllerToken(key, token, time.Now())
}

// Authorize reports whether the request may read the controller API on
// the main listener (device list, stats): either a valid admin session
// cookie or a valid controller token (ADR-015 — the hub's public
// surface shows nothing to anonymous readers; setup mode shows nothing
// to anyone until the admin exists).
func (s *Server) Authorize(r *http.Request) bool {
	key := s.signingKey()
	if key == "" {
		return false
	}
	if tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); tok != r.Header.Get("Authorization") &&
		ValidControllerToken(key, tok, time.Now()) {
		return true
	}
	if c, err := r.Cookie("or_admin"); err == nil && ValidSessionCookie(key, c.Value, time.Now()) {
		return true
	}
	return false
}

// Handler builds the admin routes: the single-page UI under /admin/ and
// the JSON API under /admin/api/.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/api/bootstrap", s.handleBootstrap)
	// First-run setup wizard (fresh data dir): create the admin, enroll
	// the authenticator, confirm — then the normal gate takes over.
	mux.HandleFunc("POST /admin/api/setup", s.handleSetup)
	mux.HandleFunc("GET /admin/api/setup/enroll", s.handleSetupEnroll)
	mux.HandleFunc("GET /admin/api/setup/qr.png", s.handleSetupQR)
	mux.HandleFunc("POST /admin/api/setup/confirm", s.handleSetupConfirm)
	mux.HandleFunc("POST /admin/api/login", s.handleLogin)
	mux.HandleFunc("POST /admin/api/logout", s.auth(s.handleLogout))
	mux.HandleFunc("GET /admin/api/session", s.auth(s.handleSessionProbe))
	mux.HandleFunc("GET /admin/api/devices", s.auth(s.handleDevices))
	mux.HandleFunc("GET /admin/api/sessions", s.auth(s.handleSessions))
	mux.HandleFunc("PATCH /admin/api/devices/{id}", s.auth(s.handlePatchDevice))
	mux.HandleFunc("DELETE /admin/api/devices/{id}", s.auth(s.handleDeleteDevice))
	mux.HandleFunc("POST /admin/api/devices/{id}/reset-key", s.auth(s.handleResetKey))
	mux.HandleFunc("POST /admin/api/devices/{id}/kick", s.auth(s.handleKickDevice))
	mux.HandleFunc("POST /admin/api/devices/{id}/kick-session", s.auth(s.handleKickSession))
	mux.HandleFunc("POST /admin/api/devices/{id}/wake", s.auth(s.handleWakeDevice))
	// Device-list preview thumbnail (JPEG): asks the agent for one tiny
	// screenshot. The UI polls it only while the list is open; the
	// per-device toggle gates it.
	mux.HandleFunc("GET /admin/api/devices/{id}/preview.jpg", s.auth(s.handleDevicePreview))
	mux.HandleFunc("POST /admin/api/deploy", s.auth(s.handleDeploy))
	mux.HandleFunc("POST /admin/api/firewall", s.auth(s.handleFirewall))
	// Controller-token mint for the already-authenticated browser
	// (ADR-015): the admin plane's own UI hands its session to the
	// controller app, so View never asks for a second TOTP entry.
	mux.HandleFunc("GET /admin/api/controller-token", s.auth(s.handleControllerToken))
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
		key := s.signingKey()
		c, err := r.Cookie("or_admin")
		if key == "" || err != nil || !ValidSessionCookie(key, c.Value, time.Now()) {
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

// handleControllerToken mints a view-session token for the current
// admin session (ADR-015). Same token the TOTP exchange would produce —
// 30 days, verified at hello — just without re-typing the code in a
// browser that already proved possession of the secret.
func (s *Server) handleControllerToken(w http.ResponseWriter, _ *http.Request) {
	token, err := s.IssueControllerToken()
	if err != nil {
		http.Error(w, "token issue failed", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "ttl_days": 30})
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
		Username string `json:"username"`
		Password string `json:"password"`
		Code     string `json:"code"`
		Remember bool   `json:"remember"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.audit(r.Context(), "admin-failed", "admin.login_failed", "bad payload")
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad payload"})
		return
	}
	details := ""
	switch s.authMode() {
	case "setup":
		writeJSON(w, http.StatusConflict, map[string]string{"error": "setup required: open /admin/ to create the admin account"})
		return
	case "password":
		// Login + password + TOTP: the full factor set.
		u := s.userSnapshot()
		if u == nil || body.Username == "" || body.Password == "" ||
			body.Username != u.Username || !VerifyPassword(u.PasswordHash, body.Password) {
			s.audit(r.Context(), "admin-failed", "admin.login_failed", "bad credentials")
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid credentials"})
			return
		}
		if !VerifyCode(u.TOTPSecret, body.Code, time.Now()) {
			s.audit(r.Context(), "admin-failed", "admin.login_failed", "bad TOTP code")
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid code"})
			return
		}
		details = "password+totp ok"
	default: // legacy: code-only login (pre-account data dirs)
		if !VerifyCode(s.signingKey(), body.Code, time.Now()) {
			s.audit(r.Context(), "admin-failed", "admin.login_failed", "bad TOTP code")
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid code"})
			return
		}
		details = "totp ok"
	}
	ttl := SessionCookieTTL
	if body.Remember {
		ttl = TrustedCookieTTL
		details += " (trusted browser, 30d)"
	}
	val, err := NewSessionCookieTTL(s.signingKey(), time.Now(), ttl)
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

// userSnapshot returns a copy of the account row (nil in setup mode).
func (s *Server) userSnapshot() *store.AdminUser {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.user == nil {
		return nil
	}
	u := *s.user
	return &u
}

// bootstrap tells the login page which gate to render and whether a
// valid session is already present (any mode). Safe to expose: an
// unauthenticated response carries only the mode, never the username.
func (s *Server) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"mode": s.authMode()}
	if key := s.signingKey(); key != "" {
		if c, err := r.Cookie("or_admin"); err == nil && ValidSessionCookie(key, c.Value, time.Now()) {
			out["authed"] = true
			if u := s.userSnapshot(); u != nil {
				out["user"] = u.Username
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// rateLimited wraps the per-IP budget for the unauthenticated setup
// endpoints (a fresh hub's wizard is public until completed).
func (s *Server) rateLimited(w http.ResponseWriter, r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if !s.limit.Allow(host) {
		w.Header().Set("Retry-After", "30")
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limited"})
		return false
	}
	return true
}

// handleSetup creates the admin account (first run only): login +
// password + a generated TOTP secret awaiting enrollment. The response
// carries the secret and provisioning URI for the QR step.
func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	if !s.rateLimited(w, r) {
		return
	}
	if s.authMode() != "setup" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "admin already exists"})
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad payload"})
		return
	}
	if !adminNameRe.MatchString(body.Username) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "username must be 3-32 characters: letters, digits, . _ -"})
		return
	}
	if len(body.Password) < 8 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": errShortPassword.Error()})
		return
	}
	hash, err := HashPassword(body.Password)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "hash failed"})
		return
	}
	secret, err := GenerateSecret()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "secret generation failed"})
		return
	}
	u := store.AdminUser{Username: body.Username, PasswordHash: hash, TOTPSecret: secret}
	if err := s.store.AdminAccountCreate(r.Context(), u); err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "admin already exists"})
		return
	}
	s.mu.Lock()
	s.user = &u
	s.mu.Unlock()
	s.audit(r.Context(), "setup", "admin.account_created", "user "+u.Username)
	writeJSON(w, http.StatusOK, map[string]string{
		"secret": secret,
		"uri":    ProvisioningURI(secret, "OpenRelay", u.Username),
	})
}

// enrollReports whether the wizard's QR step is live: an account
// exists but the TOTP enrollment is not confirmed yet.
func (s *Server) enrollReady() bool {
	u := s.userSnapshot()
	return u != nil && !u.TOTPOn
}

// handleSetupEnroll re-serves the enrollment secret and URI (browser
// reload mid-wizard must not lose the QR). Unrated: a GET cannot create
// or confirm anything, and the boot probe fires on every wizard load —
// the per-IP budget is reserved for the mutating POSTs.
func (s *Server) handleSetupEnroll(w http.ResponseWriter, r *http.Request) {
	if !s.enrollReady() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "no pending enrollment"})
		return
	}
	u := s.userSnapshot()
	writeJSON(w, http.StatusOK, map[string]string{
		"secret": u.TOTPSecret,
		"uri":    ProvisioningURI(u.TOTPSecret, "OpenRelay", u.Username),
	})
}

// handleSetupQR renders the provisioning URI as a PNG for the wizard.
func (s *Server) handleSetupQR(w http.ResponseWriter, r *http.Request) {
	if !s.enrollReady() {
		http.NotFound(w, r)
		return
	}
	u := s.userSnapshot()
	png, err := qrcode.New(ProvisioningURI(u.TOTPSecret, "OpenRelay", u.Username), qrcode.Medium)
	if err != nil {
		http.Error(w, "qr render failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	out, err := png.PNG(256)
	if err != nil {
		http.Error(w, "png encode failed", http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(out)
}

// handleSetupConfirm verifies the first TOTP code: from here the
// account is live, the wizard issues a session cookie directly.
func (s *Server) handleSetupConfirm(w http.ResponseWriter, r *http.Request) {
	if !s.rateLimited(w, r) {
		return
	}
	if !s.enrollReady() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "no pending enrollment"})
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad payload"})
		return
	}
	u := s.userSnapshot()
	if !VerifyCode(u.TOTPSecret, body.Code, time.Now()) {
		s.audit(r.Context(), "admin-failed", "admin.enroll_failed", "bad TOTP code")
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid code"})
		return
	}
	if err := s.store.AdminAccountConfirmTOTP(r.Context()); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "confirm failed"})
		return
	}
	s.mu.Lock()
	s.user.TOTPOn = true
	s.secret = s.user.TOTPSecret
	s.mode = "password"
	s.mu.Unlock()
	val, err := NewSessionCookieTTL(s.secret, time.Now(), SessionCookieTTL)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cookie"})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: "or_admin", Value: val, Path: "/admin",
		MaxAge: int(SessionCookieTTL.Seconds()), HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil,
	})
	s.audit(r.Context(), "admin", "admin.enrolled", "user "+u.Username)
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
	controllers := 0
	if s.hub != nil {
		controllers = s.hub.OnlineControllers()
	}
	writeJSON(w, http.StatusOK, map[string]any{"authenticated": true, "controllers": controllers})
}

// deviceRow is the full admin view of a device: everything the public
// /api/devices hides (key fingerprint, first/last seen) plus the live
// online flag from the hub.
type deviceRow struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Platform  string `json:"platform"`
	Mode      string `json:"mode"`
	Online    bool   `json:"online"`
	KeyFP     string `json:"key_fingerprint,omitempty"`
	WoLMAC    string `json:"wol_mac,omitempty"`
	Previews  bool   `json:"previews"`
	FirstSeen int64  `json:"first_seen"`
	LastSeen  int64  `json:"last_seen"`
	// Session is the device's current view session (transport, start,
	// relayed bytes), nil when idle.
	Session *signaling.SessionInfo `json:"session,omitempty"`
	// Logins lists the host's interactive login sessions (session
	// targeting): who is logged on where, per the freshest hello. Nil
	// when offline or not advertised.
	Logins []signaling.LoginSession `json:"logins,omitempty"`
}

func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	devices, err := s.store.ListDevices(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "list failed"})
		return
	}
	rows := make([]deviceRow, 0, len(devices))
	for _, d := range devices {
		online := false
		if s.hub != nil {
			online = s.hub.IsOnline(d.ID)
		}
		row := deviceRow{
			ID: d.ID, Name: d.Name, Platform: d.Platform, Mode: d.Mode,
			Online:    online,
			KeyFP:     keyFingerprint(d.PublicKey),
			WoLMAC:    d.WoLMAC,
			Previews:  d.Previews,
			FirstSeen: d.FirstSeenAt.Unix(),
			LastSeen:  d.LastSeenAt.Unix(),
		}
		if s.hub != nil {
			if si, ok := s.hub.DeviceSession(d.ID); ok {
				row.Session = &si
			}
			row.Logins = s.hub.DeviceLogins(d.ID)
		}
		rows = append(rows, row)
	}
	writeJSON(w, http.StatusOK, rows)
}

// sessionRow is the admin view of one finished session. Controller ids
// are resolved to names client-side from the devices listing (both call
// the same authed API).
type sessionRow struct {
	ID          int64  `json:"id"`
	Device      string `json:"device"`
	Controller  string `json:"controller"`
	Transport   string `json:"transport,omitempty"`
	StartedAt   int64  `json:"started_at"`
	EndedAt     int64  `json:"ended_at"`
	DurationMS  int64  `json:"duration_ms"`
	BytesTX     int64  `json:"bytes_tx"` // -1 = unknown (p2p)
	InputEvents int64  `json:"input_events"`
	InputBad    int64  `json:"input_bad"`
	Actions     int64  `json:"actions"`
	Transfers   int64  `json:"transfers"`
	Terms       int64  `json:"terms"`
	Audios      int64  `json:"audios"`
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	rows, err := s.store.ListSessions(r.Context(), limit, r.URL.Query().Get("device"))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "list sessions failed"})
		return
	}
	out := make([]sessionRow, 0, len(rows))
	for _, sr := range rows {
		out = append(out, sessionRow{
			ID: sr.ID, Device: sr.DeviceID, Controller: sr.Controller,
			Transport: sr.Transport, StartedAt: sr.StartedAt, EndedAt: sr.EndedAt,
			DurationMS: sr.DurationMS, BytesTX: sr.BytesTX,
			InputEvents: sr.InputEvents, InputBad: sr.InputBad,
			Actions: sr.Actions, Transfers: sr.Transfers,
			Terms: sr.Terms, Audios: sr.Audios,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handlePatchDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Name     *string `json:"name"`
		Mode     *string `json:"mode"`
		Previews *bool   `json:"previews"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || (body.Name == nil && body.Mode == nil && body.Previews == nil) {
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
	if body.Previews != nil {
		if err := s.store.SetDevicePreviews(r.Context(), id, *body.Previews); err != nil {
			writeJSON(w, statusFor(err), map[string]string{"error": "previews toggle failed"})
			return
		}
		changed = append(changed, "previews="+strconv.FormatBool(*body.Previews))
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

// handleDeleteDevice removes the device registration entirely. Combined
// with a kick this is full revocation; without it, the agent simply
// re-registers on its next reconnect (TOFU).
func (s *Server) handleDeleteDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.store.DeleteDevice(r.Context(), id); err != nil {
		writeJSON(w, statusFor(err), map[string]string{"error": "delete failed"})
		return
	}
	if s.hub != nil {
		s.hub.KickDevice(id)
	}
	s.audit(r.Context(), "admin", "device.delete", id)
	s.log.Warn("device deleted by admin вЂ” a reconnecting device re-registers from scratch", "device", id)
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// handleKickDevice drops a live signaling connection. The agent treats it
// as a normal transport failure and reconnects (useful after a key reset
// to force re-auth, or to terminate an active relay path).
func (s *Server) handleKickDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.hub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "no hub"})
		return
	}
	if !s.hub.KickDevice(id) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "device is offline"})
		return
	}
	s.audit(r.Context(), "admin", "device.kick", id)
	writeJSON(w, http.StatusOK, map[string]string{"status": "kicked"})
}

// handleKickSession ends the device's active view session (ctrl event
// kick-session): the controller gets the standard session-ended notice
// and the agent stays connected — unlike KickDevice, which drops the
// whole signaling connection for the revocation flow.
func (s *Server) handleKickSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.hub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "no hub"})
		return
	}
	if !s.hub.KickSession(id) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "no active session"})
		return
	}
	s.audit(r.Context(), "admin", "device.kick-session", id)
	writeJSON(w, http.StatusOK, map[string]string{"status": "kicked"})
}

// handleWakeDevice broadcasts a Wake-on-LAN magic packet on the hub's LAN
// for the device's stored MAC. An operator action like kick: TOTP-gated,
// audit-logged; the packet itself carries nothing sensitive (a MAC the
// LAN already knows).
func (s *Server) handleWakeDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	dev, err := s.store.GetDevice(r.Context(), id)
	if err != nil {
		writeJSON(w, statusFor(err), map[string]string{"error": "device not found"})
		return
	}
	if dev.WoLMAC == "" {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "no wake mac recorded; the device needs to reconnect with a wol-capable agent",
		})
		return
	}
	sent, err := s.wake(r.Context(), dev.WoLMAC)
	if err != nil {
		s.log.Warn("wake failed", "device", id, "mac", dev.WoLMAC, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "wake failed"})
		return
	}
	s.audit(r.Context(), "admin", "device.wake", id+" mac="+dev.WoLMAC+" packets="+strconv.Itoa(sent))
	s.log.Info("wake packet sent", "device", id, "mac", dev.WoLMAC, "packets", sent)
	writeJSON(w, http.StatusOK, map[string]any{"status": "woke", "mac": dev.WoLMAC, "packets": sent})
}

// handleDevicePreview serves one device-list thumbnail (JPEG) by asking
// the agent over the signaling connection. The browser polls it while
// the devices list is open; the per-device toggle and the agent-side
// flag both gate it. It is a screenshot of the host's desktop, so it
// never caches.
func (s *Server) handleDevicePreview(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	dev, err := s.store.GetDevice(r.Context(), id)
	if err != nil {
		writeJSON(w, statusFor(err), map[string]string{"error": "device not found"})
		return
	}
	if !dev.Previews {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "previews disabled for this device"})
		return
	}
	if !s.hub.IsOnline(id) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "device is offline"})
		return
	}
	jpeg, err := s.hub.Preview(id, 4*time.Second)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(jpeg)
}

// handleDeploy installs the agent service on a remote Windows host over
// WinRM, bootstrapping it via WMI when the target has it disabled
// (ADR-014). The admin TOTP session is the authorization; the operator
// provides the target's admin credentials and they are used transiently
// for this request only — never stored, never logged, never audited.
// Synchronous: the install (download + service start) runs while the
// request waits, and the response carries the per-step log.
func (s *Server) handleDeploy(w http.ResponseWriter, r *http.Request) {
	if s.deploy == nil || s.hubURL == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "remote deploy unavailable (no hub url configured)",
		})
		return
	}
	var body struct {
		Host string `json:"host"`
		User string `json:"user"`
		Pass string `json:"pass"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	host := strings.TrimSpace(body.Host)
	user := strings.TrimSpace(body.User)
	if host == "" || user == "" || body.Pass == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "host, user and pass are required"})
		return
	}
	// Record which devices were online before the install, so the
	// post-install step can tell "the agent registered" from "was already
	// talking to us". Skipped when there is no hub (deploy then degrades
	// to the service-level verify inside the deployer).
	before, canVerify := s.onlineSnapshot(r.Context())
	steps := s.deploy.Deploy(remotedeploy.Params{
		Host:          host,
		User:          user,
		Pass:          body.Pass,
		InstallScript: httpapi.InstallScriptFor(s.hubURL, isTLSURL(s.hubURL)),
	})
	installOK := true
	for _, st := range steps {
		if !st.OK {
			installOK = false
		}
	}
	ok := installOK
	// The service being Running proved nothing once: the supervisor could
	// sit in a silent spawn loop while SCM reports green. The install is
	// only a success when the agent actually registered with the hub.
	if ok && canVerify {
		online := s.verifyDeviceOnline(r.Context(), before, host)
		steps = append(steps, online)
		if !online.OK {
			ok = false
		}
	}
	detail := host + " user=" + user
	switch {
	case ok:
		detail += " result=installed"
	case installOK:
		detail += " result=no-registration"
	default:
		detail += " result=failed"
	}
	s.audit(r.Context(), "admin", "device.deploy", detail)
	if ok {
		s.log.Info("remote deploy complete", "host", host, "user", user)
	} else {
		s.log.Warn("remote deploy failed", "host", host, "user", user)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": ok, "steps": steps})
}

// handleFirewall installs the Windows Firewall inbound rule for the hub
// port (netsh under the hood — the server process must run elevated).
// The rule name carries the port, so re-running after a listen-address
// change replaces cleanly.
func (s *Server) handleFirewall(w http.ResponseWriter, r *http.Request) {
	if s.firewall == nil || s.hubPort == 0 {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "firewall installer unavailable (no hub port wired)",
		})
		return
	}
	out, err := s.firewall(s.hubPort)
	detail := fmt.Sprintf("port=%d ok=%v", s.hubPort, err == nil)
	s.audit(r.Context(), "admin", "hub.firewall", detail)
	if err != nil {
		s.log.Warn("firewall rule failed", "port", s.hubPort, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error":  err.Error() + ": " + firstLine(out),
			"output": out,
		})
		return
	}
	s.log.Info("firewall rule installed", "port", s.hubPort)
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "port": s.hubPort, "output": out})
}

// firstLine returns the first non-empty line of a command output, for
// compact error surfaces in the UI toast.
func firstLine(s string) string {
	for _, ln := range strings.Split(s, "\n") {
		ln = strings.TrimSpace(ln)
		if ln != "" {
			return ln
		}
	}
	return ""
}

// Deploy registration-verify knobs. The agent normally registers seconds
// after the service starts; the budget exists for slow first boots
// (defender scans of a fresh 12 MB exe, sluggish VMs). Overridden in tests.
var (
	deployOnlineWait = 45 * time.Second
	deployOnlinePoll = 1500 * time.Millisecond
)

// onlineSnapshot records which devices were online before an install.
// ok is false when there is no hub or the registry failed — the online
// step is then skipped entirely.
func (s *Server) onlineSnapshot(ctx context.Context) (map[string]bool, bool) {
	if s.hub == nil {
		return nil, false
	}
	devs, err := s.store.ListDevices(ctx)
	if err != nil {
		return nil, false
	}
	before := make(map[string]bool, len(devs))
	for _, d := range devs {
		before[d.ID] = s.hub.IsOnline(d.ID)
	}
	return before, true
}

// verifyDeviceOnline waits until the freshly installed agent proves
// itself by registering with the hub, or the budget runs out. Two green
// paths, checked on every poll: a device whose name matches the target
// host is online (the deployed machine, fresh or redeployed — the host
// must be a machine name; IPs never match); or a device that was offline
// (or unknown) at the snapshot comes online — a fresh install on a host
// addressed by IP. A redeploy-by-IP of an already-online machine matches
// neither and honestly times out.
func (s *Server) verifyDeviceOnline(ctx context.Context, before map[string]bool, host string) remotedeploy.Step {
	deadline := time.Now().Add(deployOnlineWait)
	for {
		if label, ok := s.matchedOnlineDevice(ctx, host); ok {
			return remotedeploy.Step{Name: "device online", OK: true, Detail: label + " online"}
		}
		if label, ok := s.newlyOnlineDevice(ctx, before); ok {
			return remotedeploy.Step{Name: "device online", OK: true, Detail: label + " registered"}
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return remotedeploy.Step{Name: "device online", OK: false, Detail: "request cancelled while waiting for the agent to register"}
		case <-time.After(deployOnlinePoll):
		}
	}
	return remotedeploy.Step{Name: "device online", OK: false,
		Detail: fmt.Sprintf("no device registered within %s — the service is running but the agent is not reaching the hub; check service.log in the agent state dir on the host", deployOnlineWait)}
}

// matchedOnlineDevice finds an online device whose name matches the
// deploy host (host may carry a domain suffix; IPs never match).
func (s *Server) matchedOnlineDevice(ctx context.Context, host string) (string, bool) {
	short := strings.ToLower(host)
	if i := strings.IndexByte(short, '.'); i > 0 {
		short = short[:i]
	}
	devs, err := s.store.ListDevices(ctx)
	if err != nil {
		return "", false
	}
	for _, d := range devs {
		if s.hub.IsOnline(d.ID) && strings.EqualFold(d.Name, short) {
			return devLabel(d), true
		}
	}
	return "", false
}

// newlyOnlineDevice finds a device that is online now but was offline or
// unknown at the snapshot.
func (s *Server) newlyOnlineDevice(ctx context.Context, before map[string]bool) (string, bool) {
	devs, err := s.store.ListDevices(ctx)
	if err != nil {
		return "", false
	}
	for _, d := range devs {
		if s.hub.IsOnline(d.ID) && !before[d.ID] {
			return devLabel(d), true
		}
	}
	return "", false
}

// devLabel renders a device for a step detail: NAME (id8).
func devLabel(d store.Device) string {
	id := d.ID
	if len(id) > 8 {
		id = id[:8]
	}
	return d.Name + " (" + id + ")"
}

// isTLSURL reports whether the advertised hub URL is https.
func isTLSURL(u string) bool {
	return strings.HasPrefix(u, "https://")
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	var (
		list []store.AuditEntry
		err  error
	)
	if actor, action := r.URL.Query().Get("actor"), r.URL.Query().Get("action"); actor != "" || action != "" {
		list, err = s.store.ListAuditFiltered(r.Context(), limit, actor, action)
	} else {
		list, err = s.store.ListAudit(r.Context(), limit)
	}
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
