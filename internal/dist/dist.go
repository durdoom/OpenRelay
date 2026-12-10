// Package dist embeds agent binaries so the server can hand out
// version-matched agents at /dl/... (Wazuh-style one-line deploy). The
// artifacts are not committed: cmd/gen-dist cross-compiles them into
// internal/dist/files before the server is built (CI, release, Docker,
// scripts). A fresh checkout has only .gitkeep — such a server build
// still compiles, and /dl serves a build hint instead of binaries.
package dist

import (
	"embed"
	"io/fs"
	"sort"
)

//go:embed all:files
var embedded embed.FS

// FS returns the artifact directory as an fs.FS rooted at files/.
func FS() fs.FS {
	sub, err := fs.Sub(embedded, "files")
	if err != nil {
		panic("dist: " + err.Error()) // embedded layout is fixed at build time
	}
	return sub
}

// Names lists the embedded agent artifact names, sorted, excluding the
// .gitkeep placeholder. Empty for builds without gen-dist artifacts.
func Names() ([]string, error) {
	ents, err := fs.ReadDir(embedded, "files")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		if !e.IsDir() && e.Name() != ".gitkeep" {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}
