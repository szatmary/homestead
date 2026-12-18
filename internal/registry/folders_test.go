package registry

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// configWith is a configuration blob that lists volumes.
func configWith(volumes ...string) map[string]any {
	listed := map[string]any{}
	for _, v := range volumes {
		listed[v] = map[string]any{}
	}
	return map[string]any{"os": "linux", "architecture": "amd64", "config": map[string]any{"Volumes": listed}}
}

// The folders of a single image are its configuration's volumes, cleaned,
// sorted, and each once; a volume that isn't an absolute path is left out.
// An image with none has none.
func TestFoldersSingleManifest(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/app/manifests/1":
			writeJSON(w, OCIManifest, map[string]any{"config": map[string]any{"digest": "sha256:abc123"}})
		case "/v2/app/blobs/sha256:abc123":
			writeJSON(w, "application/octet-stream", configWith("/config", "/cache/", "/cache", "data/", "/srv/../logs"))
		case "/v2/plain/manifests/1":
			writeJSON(w, DockerManifest, map[string]any{"config": map[string]any{"digest": "sha256:def456"}})
		case "/v2/plain/blobs/sha256:def456":
			writeJSON(w, "application/octet-stream", map[string]any{"os": "linux", "architecture": "amd64", "config": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	})
	got, err := c.Folders(context.Background(), "example.test/app:1")
	if want := []string{"/cache", "/config", "/logs"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, %v; want %q", got, err, want)
	}
	if got, err := c.Folders(context.Background(), "example.test/plain:1"); err != nil || len(got) != 0 {
		t.Errorf("an image with no volumes: got %q, %v; want none", got, err)
	}
}

// An image published for several platforms is read as built for the first
// its index lists, past its attestations.
func TestFoldersIndex(t *testing.T) {
	first := "sha256:0123456789abcdef"
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/app/manifests/1":
			writeJSON(w, OCIIndex, map[string]any{"manifests": []map[string]any{
				{"digest": "sha256:aaaa", "platform": map[string]any{"os": "unknown", "architecture": "unknown"}},
				{"digest": first, "platform": map[string]any{"os": "linux", "architecture": "arm64"}},
				{"digest": "sha256:bbbb", "platform": map[string]any{"os": "linux", "architecture": "amd64"}},
			}})
		case "/v2/app/manifests/" + first:
			writeJSON(w, OCIManifest, map[string]any{"config": map[string]any{"digest": "sha256:cccc"}})
		case "/v2/app/blobs/sha256:cccc":
			writeJSON(w, "application/octet-stream", configWith("/data"))
		default:
			http.NotFound(w, r)
		}
	})
	got, err := c.Folders(context.Background(), "example.test/app:1")
	if want := []string{"/data"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, %v; want %q", got, err, want)
	}
}

// An index whose first image has no digest to ask for, or is an index
// itself, is refused.
func TestFoldersRefusesBadIndex(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		entry := func(digest string) map[string]any {
			return map[string]any{"manifests": []map[string]any{{"digest": digest, "platform": map[string]any{"os": "linux", "architecture": "amd64"}}}}
		}
		switch r.URL.Path {
		case "/v2/app/manifests/bad":
			writeJSON(w, OCIIndex, entry("../../etc"))
		case "/v2/app/manifests/nested":
			writeJSON(w, OCIIndex, entry("sha256:abcd"))
		case "/v2/app/manifests/sha256:abcd":
			writeJSON(w, OCIIndex, entry("sha256:abcd"))
		default:
			http.NotFound(w, r)
		}
	})
	for tag, want := range map[string]string{"bad": "../../etc", "nested": "an index itself"} {
		_, err := c.Folders(context.Background(), "example.test/app:"+tag)
		if err == nil || !strings.Contains(err.Error(), "reading the folders of example.test/app:"+tag) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want one naming the image and %q", tag, err, want)
		}
	}
}
