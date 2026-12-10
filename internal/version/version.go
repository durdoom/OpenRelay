// Package version carries the build version for all OpenRelay binaries.
package version

// Version is set at build time via
// -ldflags "-X openrelay/internal/version.Version=...".
var Version = "dev"

// String returns the current version string.
func String() string {
	return Version
}
