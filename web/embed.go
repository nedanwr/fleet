// Package web embeds the compiled Effect UI dashboard into the plane binary.
//
// Run `pnpm build` in this directory (or `make web`) to populate dist/.
// Without it the plane still builds, using only the committed placeholder,
// and serves no dashboard.
package web

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var dist embed.FS

// Dist returns the compiled UI rooted at dist/.
func Dist() fs.FS {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err) // dist is embedded at build time, so this cannot fail
	}
	return sub
}

// Built reports whether a compiled UI was embedded, as opposed to only the
// placeholder kept in git.
func Built() bool {
	_, err := fs.Stat(Dist(), "index.html")
	return err == nil
}
