// Agent auto-update (ADR-011). The updater polls the hub's
// /dl/manifest.json: gen-dist stamps every artifact set with a version
// (the git short hash) and per-file sha256 digests. A manifest version
// different from the agent's own triggers a download of this platform's
// artifact, digest verification, and a self-replace followed by an
// exit — the service supervisor (Windows), systemd Restart=always
// (Linux) or launchd KeepAlive (macOS) brings the process back on the
// new binary. Trust model: manifest and artifact ride the same channel
// the initial deployment used, and the digest binds them together; no
// signature beyond that. Direct (unsupervised) runs on Windows only
// report the available update — nothing would restart them after exit.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"openrelay/internal/dist"
	"openrelay/internal/version"
)

const (
	updateGetTimeout  = 15 * time.Second // manifest is tiny
	updateGetCap      = 1 << 20          // 1 MiB manifest ceiling
	updateDLTimeout   = 10 * time.Minute // ~15 MB artifact over slow VPN
	updateDLCap       = 64 << 20         // 64 MiB artifact ceiling
	updateInterval    = time.Hour        // re-check cadence
	updateIntervalJit = 5 * time.Minute  // extra jitter per cycle
)

// Initial poll delay is mutable: -update-delay (tests) overrides it.
var (
	updateInitialDelay  = 2 * time.Minute // let registration settle first
	updateInitialSpread = 3 * time.Minute // jitter so fleets don't stampede
)

// updater runs the poll/apply loop. swap is the platform self-replace
// (package var so tests can stub it — the real one exits the process).
type updater struct {
	base       string // http origin of the hub, e.g. http://host:8080
	partDir    string // same directory as the running exe (same volume)
	supervised bool   // something restarts us after exit
	log        *slog.Logger
	swap       func(newFile string) error
	client     *http.Client
	dlClient   *http.Client
}

// httpBase derives the manifest/download origin from the signaling URL:
// ws://host:8080/ws -> http://host:8080.
func httpBase(server string) string {
	u, err := url.Parse(server)
	if err != nil {
		return ""
	}
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	}
	u.Path, u.RawQuery, u.Fragment = "", "", ""
	return u.String()
}

// startUpdater launches the poll loop; never blocks the caller.
func startUpdater(ctx context.Context, server, exeDir string, supervised bool, log *slog.Logger) {
	base := httpBase(server)
	if base == "" {
		log.Info("auto-update disabled: cannot derive hub origin from server URL", "server", server)
		return
	}
	u := &updater{
		base:       base,
		partDir:    exeDir,
		supervised: supervised,
		log:        log,
		swap:       swapIntoPlace,
		client:     &http.Client{Timeout: updateGetTimeout},
		dlClient:   &http.Client{Timeout: updateDLTimeout},
	}
	go u.run(ctx)
}

func (u *updater) run(ctx context.Context) {
	// A panic here would take the whole agent down; confine it to the
	// updater goroutine and let the next poll retry.
	defer func() {
		if r := recover(); r != nil {
			u.log.Error("updater crashed", "panic", r)
		}
	}()
	delay := updateInitialDelay + jitter(updateInitialSpread)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if err := u.pollOnce(ctx); err != nil {
			u.log.Info("update check", "err", err)
		}
		timer.Reset(updateInterval + jitter(updateIntervalJit))
	}
}

// jitter adds a random 0..n offset; zero-safe (Intn panics on 0).
func jitter(n time.Duration) time.Duration {
	if n <= 0 {
		return 0
	}
	return time.Duration(rand.Intn(int(n)))
}

// pollOnce is one manifest check; nil means "checked, nothing to do".
func (u *updater) pollOnce(ctx context.Context) error {
	m, err := u.fetchManifest(ctx)
	if err != nil {
		return err
	}
	if m.Version == version.String() {
		u.log.Debug("agent is up to date", "version", m.Version)
		return nil
	}
	name, entry, ok := artifactFor(m)
	if !ok {
		return fmt.Errorf("manifest %s has no artifact for %s/%s", m.Version, runtime.GOOS, runtime.GOARCH)
	}
	u.log.Info("agent update available", "from", version.String(), "to", m.Version)
	if !u.supervised {
		u.log.Info("not supervised: restart the agent (or install the service) to apply")
		return nil
	}
	part, err := u.downloadVerify(ctx, name, entry)
	if err != nil {
		return err
	}
	u.log.Info("binary verified, swapping and restarting", "version", m.Version, "bytes", entry.Size)
	return u.swap(part)
}

// fetchManifest GETs and decodes /dl/manifest.json.
func (u *updater) fetchManifest(ctx context.Context) (dist.Manifest, error) {
	var m dist.Manifest
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.base+"/dl/manifest.json", nil)
	if err != nil {
		return m, err
	}
	resp, err := u.client.Do(req)
	if err != nil {
		return m, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return m, fmt.Errorf("manifest: %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, updateGetCap))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return m, fmt.Errorf("manifest: %w", err)
	}
	if m.Version == "" || len(m.Files) == 0 {
		return m, fmt.Errorf("manifest: empty version or file list")
	}
	return m, nil
}

// artifactFor picks this platform's artifact from the manifest.
func artifactFor(m dist.Manifest) (string, dist.Entry, bool) {
	name := runtime.GOOS + "-" + runtime.GOARCH
	for _, cand := range []string{"openrelay-agent-" + name + ".exe", "openrelay-agent-" + name} {
		if e, ok := m.Files[cand]; ok {
			return cand, e, true
		}
	}
	return "", dist.Entry{}, false
}

// downloadVerify fetches the artifact into partDir (same volume as the
// running exe so the swap is a rename), checking size and sha256 on the
// way in. A mismatch leaves nothing behind.
func (u *updater) downloadVerify(ctx context.Context, name string, want dist.Entry) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.base+"/dl/"+name, nil)
	if err != nil {
		return "", err
	}
	resp, err := u.dlClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: %s", name, resp.Status)
	}
	part := filepath.Join(u.partDir, name+".part")
	f, err := os.Create(part)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, updateDLCap+1))
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(part)
		return "", fmt.Errorf("download %s: %w", name, err)
	}
	if n > updateDLCap {
		_ = os.Remove(part)
		return "", fmt.Errorf("download %s: larger than %d bytes", name, updateDLCap)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want.SHA256 {
		_ = os.Remove(part)
		return "", fmt.Errorf("download %s: sha256 %s != manifest %s", name, got, want.SHA256)
	}
	if int(n) != want.Size {
		_ = os.Remove(part)
		return "", fmt.Errorf("download %s: %d bytes != manifest %d", name, n, want.Size)
	}
	return part, nil
}

// swapIntoPlace is the real self-replace: platform swap of the running
// executable, then exit so the supervisor restarts the agent on the new
// build. os.Exit(0) makes this path untestable directly; tests stub
// swap instead.
func swapIntoPlace(newFile string) error {
	if err := swapBinary(newFile); err != nil {
		return err
	}
	os.Exit(0)
	return nil
}

// executablePath resolves the running binary (symlinks included).
func executablePath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return exe, nil
}
