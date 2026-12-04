// Package web holds the web page (spec §15), built into the binary: the
// daemon serves it at "/".
package web

import (
	"embed"
	"io/fs"
)

// dist is the page as `npm run build` writes it into dist, with the
// placeholder dist/.gitkeep, which keeps the directory in git: so dist
// compiles even before the page is built, and the all: prefix embeds it,
// since a directory that holds only files whose names begin with a dot holds
// none that go:embed takes without it.
//
//go:embed all:dist
var dist embed.FS

// FS is the built page: index.html and its assets at its root, or, in a
// binary built before the page was, the placeholder .gitkeep alone.
var FS = func() fs.FS {
	page, err := fs.Sub(dist, "dist")
	if err != nil {
		panic("web: " + err.Error()) // fs.Sub fails only for an invalid path, and "dist" is valid
	}
	return page
}()
