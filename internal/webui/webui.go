// Package webui embeds and serves the web controller client. The client is
// built from web/ into dist/ so server and client always ship the same
// version.
package webui

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var dist embed.FS

// FS returns the embedded client files rooted at dist/.
func FS() fs.FS {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		panic("webui: " + err.Error()) // unreachable: embed layout is fixed at compile time
	}
	return sub
}
