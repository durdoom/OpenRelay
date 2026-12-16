//go:build !windows

package main

import "log/slog"

// serveSpawns is a no-op off Windows: session targeting (foreign
// login-session helpers) is a Windows feature.
func serveSpawns(string, *slog.Logger) {}
