package podman

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/szatmary/homestead/internal/workload"
)

// Podman's answer, after a warning, as it gives both at once.
const imageList = `time="2027-01-01T00:00:00Z" level=warning msg="[a warning]"
[
 {"Id":"idle","Names":["docker.io/library/nginx:1"],"RepoDigests":["docker.io/library/nginx@sha256:aa"],"Size":10,"Created":100,"Containers":0},
 {"Id":"running","Names":["r.io/app:1"],"Size":20,"Created":100,"Containers":1},
 {"Id":"untagged-running","Size":20,"Created":100,"Containers":1},
 {"Id":"untagged","Size":30,"Created":100,"Containers":0},
 {"Id":"stopped","Names":["docker.io/library/redis:latest"],"Size":40,"Created":100,"Containers":0},
 {"Id":"pinned","RepoDigests":["r.io/tool@sha256:bb","r.io/tool@sha256:cc"],"Size":40,"Created":100,"Containers":0},
 {"Id":"two","Names":["r.io/two:1","r.io/two:2"],"Size":5,"Created":100,"Containers":0},
 {"Id":"hold","Names":["localhost/homestead-hold:latest"],"Size":1,"Created":100,"Containers":0}
]`

func imagesEngine(t *testing.T) (e *engine, removed *[]string) {
	t.Helper()
	e = testEngine(t, t.TempDir(), nil)
	removed = &[]string{}
	e.run = func(ctx context.Context, _ []byte, _ string, args ...string) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line := strings.Join(args, " ")
		if line == "image ls --format json" {
			return []byte(imageList), nil
		}
		*removed = append(*removed, line)
		return nil, nil
	}
	return e, removed
}

// The containers name nginx by another tag, redis with neither its
// registry's folder nor its tag, and tool by a digest and a tag.
var keepImages = []string{"docker.io/library/nginx:2", "docker.io/redis", "r.io/tool:3@sha256:cc"}

// OldImages leaves out an image that a container was made from, one that a
// container that has none now names, however it writes it, and Homestead's.
func TestOldImages(t *testing.T) {
	e, _ := imagesEngine(t)
	old, err := e.OldImages(t.Context(), keepImages)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, i := range old {
		ids = append(ids, i.ID)
	}
	if want := []string{"untagged", "idle", "two"}; !slices.Equal(ids, want) {
		t.Errorf("OldImages = %q, want %q", ids, want)
	}
}

// RemoveOldImages deletes an image by all its names, or by its ID if it has
// none, never forced and only once however often it is named, and passes over
// one that is gone, which it returns. If one is in use, it deletes none.
func TestRemoveOldImages(t *testing.T) {
	e, removed := imagesEngine(t)
	for _, used := range []string{"running", "stopped", "pinned", "hold"} {
		if _, err := e.RemoveOldImages(t.Context(), keepImages, []string{"idle", used}); !errors.Is(err, workload.ErrImageUsed) {
			t.Errorf("RemoveOldImages of %s = %v, want ErrImageUsed", used, err)
		}
	}
	if len(*removed) > 0 {
		t.Fatalf("podman was asked to %q, want nothing", *removed)
	}
	if notFound, err := e.RemoveOldImages(t.Context(), keepImages, []string{"two", "gone", "untagged", "two", "gone", "untagged"}); err != nil || !slices.Equal(notFound, []string{"gone"}) {
		t.Fatalf("RemoveOldImages = %q, %v; want gone alone not found", notFound, err)
	}
	if want := []string{"image rm r.io/two:1 r.io/two:2", "image rm untagged"}; !slices.Equal(*removed, want) {
		t.Errorf("podman was asked to %q, want %q", *removed, want)
	}
}
