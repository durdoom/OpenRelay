// Command gen-dist cross-compiles the agent for every supported target
// into internal/dist/files so the server build embeds them for the /dl
// endpoints. Run it from the repository root before building the server:
//
//	go run ./cmd/gen-dist          # version "dist"
//	OR_DIST_VERSION=v0.1.0 go run ./cmd/gen-dist
//
// The output directory is git-ignored (only .gitkeep is committed), so
// plain `go build ./...` keeps working on a fresh checkout.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
		ver = "dist"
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
	return nil
}
