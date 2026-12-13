// Command gen-dist cross-compiles the agent for every supported target
// into internal/dist/files so the server build embeds them for the /dl
// endpoints. Run it from the repository root before building the server:
//
//	go run ./cmd/gen-dist          # version = git short hash
//	OR_DIST_VERSION=v0.1.0 go run ./cmd/gen-dist
//
// It also writes manifest.json (version + per-file sha256) for the
// agents' auto-updater, served at /dl/manifest.json (ADR-011). The
// output directory is git-ignored (only .gitkeep is committed), so
// plain `go build ./...` keeps working on a fresh checkout.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"openrelay/internal/dist"
)

var targets = []struct{ goos, goarch string }{
	{"windows", "amd64"}, {"windows", "arm64"},
	{"linux", "amd64"}, {"linux", "arm64"},
	{"darwin", "amd64"}, {"darwin", "arm64"},
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "gen-dist:", err)
		os.Exit(1)
	}
}

func run() error {
	outDir := filepath.Join("internal", "dist", "files")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	ver := os.Getenv("OR_DIST_VERSION")
	if ver == "" {
		ver = gitVersion()
	}
	ldflags := fmt.Sprintf("-s -w -X openrelay/internal/version.Version=%s", ver)
	for _, t := range targets {
		name := fmt.Sprintf("openrelay-agent-%s-%s", t.goos, t.goarch)
		if t.goos == "windows" {
			name += ".exe"
		}
		dst := filepath.Join(outDir, name)
		// CGO is disabled unconditionally: the agent is pure Go, and
		// cross-compiling darwin/linux from any host must not require
		// platform C toolchains.
		cmd := exec.Command("go", "build", "-trimpath", "-ldflags", ldflags, "-o", dst, "./cmd/agent")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+t.goos, "GOARCH="+t.goarch)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s/%s: %w", t.goos, t.goarch, err)
		}
		fmt.Println("built", name)
	}
	if err := writeManifest(outDir, ver); err != nil {
		return err
	}
	fmt.Println("manifest", ver)
	return nil
}

// gitVersion names the build after the commit it was made from, so
// agents can tell builds apart without a release cadence. Outside a
// git checkout it degrades to "dist" (equality still gates updates;
// every rebuild just looks identical).
func gitVersion() string {
	out, err := exec.Command("git", "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return "dist"
	}
	return strings.TrimSpace(string(out))
}

// writeManifest hashes every artifact in outDir and writes manifest.json
// — the document agents poll for self-update decisions (ADR-011).
func writeManifest(outDir, ver string) error {
	ents, err := os.ReadDir(outDir)
	if err != nil {
		return err
	}
	m := dist.Manifest{Version: ver, Files: map[string]dist.Entry{}}
	for _, e := range ents {
		if e.IsDir() || e.Name() == "manifest.json" || e.Name() == ".gitkeep" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(outDir, e.Name()))
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		m.Files[e.Name()] = dist.Entry{SHA256: hex.EncodeToString(sum[:]), Size: len(b)}
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(outDir, "manifest.json"), append(b, '\n'), 0o644)
}
