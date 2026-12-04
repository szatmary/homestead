package daemon

import (
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/szatmary/homestead/web"
)

// get serves a request of method for path with h, and returns the response,
// its body read.
func get(t *testing.T, h http.Handler, method, path string) (*http.Response, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	resp := rec.Result()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func newPageHandler(t *testing.T, page fs.FS) http.Handler {
	t.Helper()
	h, err := pageHandler(page)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestPageServesIndexAndAssets(t *testing.T) {
	h := newPageHandler(t, fstest.MapFS{
		"index.html":      {Data: []byte("<!doctype html><title>Homestead</title>")},
		"favicon.svg":     {Data: []byte("<svg/>")},
		"assets/index.js": {Data: []byte("console.log(1)")},
		".gitkeep":        {},
	})
	for _, c := range []struct {
		path, body, contentType string
	}{
		{"/", "<!doctype html><title>Homestead</title>", "text/html"},
		{"/favicon.svg", "<svg/>", "image/svg+xml"},
		{"/assets/index.js", "console.log(1)", "text/javascript"},
	} {
		resp, body := get(t, h, http.MethodGet, c.path)
		if resp.StatusCode != http.StatusOK || body != c.body || !strings.HasPrefix(resp.Header.Get("Content-Type"), c.contentType) {
			t.Errorf("GET %s = %d %q (%s), want 200 %q (%s)", c.path, resp.StatusCode, body, resp.Header.Get("Content-Type"), c.body, c.contentType)
		}
	}
	if resp, body := get(t, h, http.MethodHead, "/"); resp.StatusCode != http.StatusOK || body != "" {
		t.Errorf("HEAD / = %d %q, want 200 and no body", resp.StatusCode, body)
	}
	// Nothing else: not the placeholder, not a directory listing, not a
	// path the page does not hold.
	for _, path := range []string{"/.gitkeep", "/assets/", "/assets", "/missing.js", "/assets/../.gitkeep"} {
		if resp, body := get(t, h, http.MethodGet, path); resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d %q, want 404", path, resp.StatusCode, body)
		}
	}
	resp, _ := get(t, h, http.MethodPost, "/")
	if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != "GET, HEAD" {
		t.Errorf("POST / = %d, Allow %q; want 405, Allow %q", resp.StatusCode, resp.Header.Get("Allow"), "GET, HEAD")
	}
}

// A binary built before the page was holds only the placeholder: "/" is a
// plain 404 that says so, never an empty page.
func TestUnbuiltPageIsNotFound(t *testing.T) {
	h := newPageHandler(t, fstest.MapFS{".gitkeep": {}})
	for _, path := range []string{"/", "/.gitkeep", "/index.html"} {
		resp, body := get(t, h, http.MethodGet, path)
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "not built") || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
			t.Errorf("GET %s of an unbuilt page = %d %q (%s), want a plain 404 saying the page was not built", path, resp.StatusCode, body, resp.Header.Get("Content-Type"))
		}
	}
}

// The page built into this binary is served whole, file for file, whether
// or not it was built: every file but the placeholder at its own path, and
// index.html at "/" too.
func TestEmbeddedPageIsServed(t *testing.T) {
	h := newPageHandler(t, web.FS)
	index, err := fs.ReadFile(web.FS, "index.html")
	built := err == nil
	resp, body := get(t, h, http.MethodGet, "/")
	switch {
	case built && (resp.StatusCode != http.StatusOK || body != string(index)):
		t.Errorf("GET / = %d %q, want 200 and index.html", resp.StatusCode, body)
	case !built && (resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "not built")):
		t.Errorf("GET / with no page built = %d %q, want a 404 saying the page was not built", resp.StatusCode, body)
	}
	err = fs.WalkDir(web.FS, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		want, err := fs.ReadFile(web.FS, name)
		if err != nil {
			return err
		}
		resp, body := get(t, h, http.MethodGet, "/"+name)
		switch {
		case strings.HasPrefix(d.Name(), "."):
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("GET /%s = %d, want 404", name, resp.StatusCode)
			}
		case name == "index.html":
			if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "./" {
				t.Errorf("GET /index.html = %d to %q, want a redirect to ./", resp.StatusCode, resp.Header.Get("Location"))
			}
		case resp.StatusCode != http.StatusOK || body != string(want):
			t.Errorf("GET /%s = %d, %d bytes; want 200 and its %d bytes", name, resp.StatusCode, len(body), len(want))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
