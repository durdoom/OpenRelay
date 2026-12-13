package dist

// Manifest is the artifact set description gen-dist writes next to the
// embedded agent binaries (manifest.json). The agent's auto-updater
// polls it at /dl/manifest.json: a version other than its own stamped
// version triggers a download, sha256 verification against the matching
// entry, and a self-replace (ADR-011).
type Manifest struct {
	Version string           `json:"version"`
	Files   map[string]Entry `json:"files"`
}

// Entry describes one artifact: size in bytes and its sha256 hex digest.
type Entry struct {
	SHA256 string `json:"sha256"`
	Size   int    `json:"size"`
}
