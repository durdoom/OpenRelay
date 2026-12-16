//go:build !windows

package session

import "log/slog"

// NewHelperSpawner returns nil off Windows: foreign-session offers are
// denied before any spawn attempt (ResolveSession rejects ids).
func NewHelperSpawner(log *slog.Logger) HelperSpawner { return nil }
