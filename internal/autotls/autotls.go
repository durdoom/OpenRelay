// Package autotls wires the Let's Encrypt autocert manager for TLS mode
// (ADR-007): automatic certificates with no manual steps, plus the HTTP
// listener handler that answers ACME challenges and redirects the rest.
package autotls

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"golang.org/x/crypto/acme/autocert"
)

// New builds an autocert manager for the given comma-separated domain
// whitelist and cache directory.
func New(domains, cacheDir string, log *slog.Logger) (*autocert.Manager, error) {
	names := splitDomains(domains)
	if len(names) == 0 {
		return nil, fmt.Errorf("no domains in %q", domains)
	}
	if cacheDir == "" {
		return nil, fmt.Errorf("acme cache dir must not be empty")
	}
	m := &autocert.Manager{
		Cache:      autocert.DirCache(cacheDir),
		Prompt:     autocert.AcceptTOS,
		HostPolicy: autocert.HostWhitelist(names...),
	}
	log.Info("TLS mode (Let's Encrypt autocert)",
		"domains", strings.Join(names, ","), "cache", cacheDir)
	return m, nil
}

// TLSConfig returns the manager's tls.Config for http.Server.TLSConfig.
func TLSConfig(m *autocert.Manager) *tls.Config {
	return m.TLSConfig()
}

// HTTPHandler returns the handler for the plain-HTTP listener: it answers
// ACME HTTP-01 challenges and redirects everything else to https.
func HTTPHandler(m *autocert.Manager) http.Handler {
	return m.HTTPHandler(nil)
}

// splitDomains parses the comma-separated whitelist, trimming and
// dropping empties.
func splitDomains(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if d := strings.ToLower(strings.TrimSpace(part)); d != "" {
			out = append(out, d)
		}
	}
	return out
}
