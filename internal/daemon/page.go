package daemon

import (
	"fmt"
	"io/fs"
	"net/http"
	"strings"

	"github.com/szatmary/homestead/web"
)

// webPage serves the web page built into this binary (web.FS) at "/" of
// every node's port: the page is the binary's, not a node's, so it is read
// once, as the binary starts. The embedded files are in memory, so reading
// them fails only if the binary is broken.
var webPage = func() http.Handler {
	h, err := pageHandler(web.FS)
	if err != nil {
		panic(err)
	}
	return h
}()

// pageHandler serves the web page (spec §15) from page, the files that `npm
// run build` wrote (web.FS): index.html at "/", and each file at its own
// path, to GET and HEAD. It serves nothing else: no directory listing, and no
// file whose name, or whose directory's, begins with a dot, as the
// placeholder .gitkeep's does. The page uses hash routes, so no other path
// stands for it. A page with no index.html was not built: every request then
// gets a plain 404 that says so, never an empty page.
func pageHandler(page fs.FS) (http.Handler, error) {
	files := map[string]string{} // the name of each file served, by its path
	err := fs.WalkDir(page, ".", func(name string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case name != "." && strings.HasPrefix(d.Name(), ".") && d.IsDir():
			return fs.SkipDir
		case strings.HasPrefix(d.Name(), ".") || !d.Type().IsRegular():
			return nil
		}
		files["/"+name] = name
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("daemon: read the web page's files: %w", err)
	}
	if _, ok := files["/index.html"]; !ok {
		return http.HandlerFunc(pageNotBuilt), nil
	}
	files["/"] = "index.html"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "the web page is read with GET or HEAD", http.StatusMethodNotAllowed)
			return
		}
		http.ServeFileFS(w, r, page, name)
	}), nil
}

// pageNotBuilt answers every request for the page of a binary built before
// the page was.
func pageNotBuilt(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "the web page was not built into this homestead binary: build it with `make build`, which builds the page first", http.StatusNotFound)
}
