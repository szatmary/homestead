package registry

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

// Digest makes one HEAD request of the manifest, for any kind of manifest,
// and none that a registry would count as a download, a token's aside.
func TestDigestAsksOnce(t *testing.T) {
	const digest = "sha256:0123456789abcdef"
	for _, token := range []bool{false, true} {
		var calls []string
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				writeJSON(w, "application/json", map[string]string{"token": "sekrit"})
				return
			}
			if token && r.Header.Get("Authorization") != "Bearer sekrit" {
				w.Header().Set("WWW-Authenticate", `Bearer realm="http://auth.test/token",service="reg.test"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			calls = append(calls, r.Method+" "+r.URL.Path)
			if got := r.Header.Get("Accept"); got != AcceptManifests {
				t.Errorf("Accept = %q, want %q", got, AcceptManifests)
			}
			w.Header().Set("Docker-Content-Digest", digest)
		})
		got, err := c.Digest(t.Context(), "example.test/team/app:1")
		if err != nil || got != digest {
			t.Errorf("token %v: Digest = %q, %v; want %q", token, got, err, digest)
		}
		if want := []string{"HEAD /v2/team/app/manifests/1"}; !slices.Equal(calls, want) {
			t.Errorf("token %v: the registry was asked %q, want %q", token, calls, want)
		}
	}
}

// A registry that gives no digest, a malformed one, or no such image is an
// error that names the image.
func TestDigestWithoutHeader(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/app/manifests/bad":
			w.Header().Set("Docker-Content-Digest", "../../etc")
		case "/v2/app/manifests/gone":
			w.WriteHeader(http.StatusNotFound)
		}
	})
	for tag, want := range map[string]string{"none": "no Docker-Content-Digest", "bad": "../../etc", "gone": "404"} {
		got, err := c.Digest(t.Context(), "example.test/app:"+tag)
		if err == nil || got != "" || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "reading the digest of example.test/app:"+tag) {
			t.Errorf("Digest of %s = %q, %v; want an error naming the image and %q", tag, got, err, want)
		}
	}
}

// Version is the version label of a single image, or of an index's first; ""
// for an image with no such label.
func TestVersion(t *testing.T) {
	const first = "sha256:0123456789abcdef"
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		config := func(digest string) map[string]any {
			return map[string]any{"config": map[string]any{"digest": digest}}
		}
		labels := func(l map[string]string) map[string]any {
			return map[string]any{"config": map[string]any{"Labels": l}}
		}
		switch r.URL.Path {
		case "/v2/app/manifests/index":
			writeJSON(w, OCIIndex, map[string]any{"manifests": []map[string]any{
				{"digest": first, "platform": map[string]any{"os": "linux", "architecture": "arm64"}},
				{"digest": "sha256:bbbb", "platform": map[string]any{"os": "linux", "architecture": "amd64"}},
			}})
		case "/v2/app/manifests/" + first, "/v2/app/manifests/single":
			writeJSON(w, OCIManifest, config("sha256:aaaa"))
		case "/v2/app/manifests/plain":
			writeJSON(w, DockerManifest, config("sha256:cccc"))
		case "/v2/app/blobs/sha256:aaaa":
			writeJSON(w, "application/octet-stream", labels(map[string]string{"org.opencontainers.image.version": "1.2.3", "other": "x"}))
		case "/v2/app/blobs/sha256:cccc":
			writeJSON(w, "application/octet-stream", labels(nil))
		default:
			http.NotFound(w, r)
		}
	})
	for tag, want := range map[string]string{"index": "1.2.3", "single": "1.2.3", "plain": ""} {
		if got, err := c.Version(t.Context(), "example.test/app:"+tag); err != nil || got != want {
			t.Errorf("Version of %s = %q, %v; want %q", tag, got, err, want)
		}
	}
	if got, err := c.Version(t.Context(), "example.test/app:gone"); err == nil {
		t.Errorf("Version of an image that isn't there = %q, want an error", got)
	}
}
