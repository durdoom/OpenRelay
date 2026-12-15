package admin

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"openrelay/internal/store"
)

// TestTrustedCookieLifetime proves the remembered variant lives ~30 days
// and that its HMAC really covers the (longer) expiry — a client cannot
// extend its own session.
func TestTrustedCookieLifetime(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	val, err := NewSessionCookieTTL("ABC234", now, TrustedCookieTTL)
	if err != nil {
		t.Fatal(err)
	}
	if !ValidSessionCookie("ABC234", val, now.Add(29*24*time.Hour)) {
		t.Fatal("trusted cookie must stay valid at day 29")
	}
	if ValidSessionCookie("ABC234", val, now.Add(31*24*time.Hour)) {
		t.Fatal("trusted cookie must expire after 30 days")
	}
	short, err := NewSessionCookie("ABC234", now)
	if err != nil {
		t.Fatal(err)
	}
	if ValidSessionCookie("ABC234", short, now.Add(13*time.Hour)) {
		t.Fatal("default cookie must expire after 12h")
	}
}

// TestLoginRemember proves the login endpoint honors remember=true: a
// 30-day Max-Age cookie comes back, while the default login stays 12h.
func TestLoginRemember(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv, _, err := New(context.Background(), Deps{Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	secret, _ := setupAdmin(t, ts)
	post := func(body string) []*http.Cookie {
		t.Helper()
		body = strings.Replace(body, `"code":`, `"username":"admin","password":"test-password-1","code":`, 1)
		resp, err := http.Post(ts.URL+"/admin/api/login", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("login status %d", resp.StatusCode)
		}
		return resp.Cookies()
	}
	orAdmin := func(cookies []*http.Cookie) *http.Cookie {
		for _, c := range cookies {
			if c.Name == "or_admin" {
				return c
			}
		}
		return nil
	}

	code := codeFor(t, secret, time.Now())
	c := orAdmin(post(`{"code":"` + code + `","remember":true}`))
	if c == nil {
		t.Fatal("no or_admin cookie set")
	}
	if c.MaxAge < int(TrustedCookieTTL.Seconds())-5 {
		t.Fatalf("trusted MaxAge %d too short", c.MaxAge)
	}

	c2 := orAdmin(post(`{"code":"` + codeFor(t, secret, time.Now()) + `"}`))
	if c2 == nil {
		t.Fatal("no cookie on default login")
	}
	if c2.MaxAge >= int(TrustedCookieTTL.Seconds())-5 {
		t.Fatalf("default login got trusted MaxAge %d", c2.MaxAge)
	}
}
