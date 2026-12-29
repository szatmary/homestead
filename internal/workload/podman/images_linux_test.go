package podman

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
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

// exitStatus is the error of a command that exited with status.
func exitStatus(t *testing.T, status int) error {
	t.Helper()
	err := exec.Command("sh", "-c", fmt.Sprintf("exit %d", status)).Run()
	if err == nil {
		t.Fatalf("sh exited with 0, want %d", status)
	}
	return err
}

// PullImage pulls an image that Podman hasn't, and does nothing for one it
// has. Its error is Podman's last line, or, once its context ended, that,
// and not the progress Podman had written.
func TestPullImage(t *testing.T) {
	const image = "registry.example.com/team/app@sha256:ab"
	missing, broken := exitStatus(t, 1), exitStatus(t, 125)
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for name, tc := range map[string]struct {
		ctx     context.Context
		exists  error
		pull    error
		pullOut string
		want    string // the error; "" for none
		pulls   bool
	}{
		"there":                 {ctx: t.Context()},
		"missing":               {ctx: t.Context(), exists: missing, pulls: true},
		"a pull that fails":     {ctx: t.Context(), exists: missing, pull: broken, pullOut: "Trying to pull\nError: manifest unknown\n", want: "Error: manifest unknown", pulls: true},
		"a Podman that fails":   {ctx: t.Context(), exists: broken, want: "exit status 125"},
		"a pull that was ended": {ctx: ended, exists: missing, pull: errors.New("signal: killed"), pullOut: "Copying blob\n", want: "context canceled", pulls: true},
	} {
		e := testEngine(t, t.TempDir(), nil)
		var calls []string
		e.run = func(_ context.Context, _ []byte, _ string, args ...string) ([]byte, error) {
			calls = append(calls, strings.Join(args, " "))
			if args[0] == "image" {
				return nil, tc.exists
			}
			return []byte(tc.pullOut), tc.pull
		}
		got := ""
		if err := e.PullImage(tc.ctx, image); err != nil {
			got = err.Error()
		}
		if got != tc.want {
			t.Errorf("%s: PullImage = %q, want %q", name, got, tc.want)
		}
		want := []string{"image exists " + image}
		if tc.pulls {
			want = append(want, "pull "+image)
		}
		if !slices.Equal(calls, want) {
			t.Errorf("%s: podman was asked to %q, want %q", name, calls, want)
		}
	}
}

// ImageDigests gives the digests of the image each of Homestead's containers
// was made from, an index's and its own, each once, and leaves out others'
// containers. An image with no registry's digest has none.
func TestImageDigests(t *testing.T) {
	const containers = `time="2027-01-01T00:00:00Z" level=warning msg="[a warning]"
[
 {"Names":["systemd-homestead-app1"],"ImageID":"one","State":"running"},
 {"Names":["systemd-homestead-app2"],"ImageID":"two","State":"exited"},
 {"Names":["systemd-homestead-app3"],"ImageID":"one","State":"running"},
 {"Names":["homestead-hold"],"ImageID":"two"},
 {"Names":["app4"],"ImageID":"one"}
]`
	const images = `[
 {"Id":"one","Names":["r.io/app:1","r.io/other:1"],"RepoDigests":["r.io/app@sha256:aa","r.io/app@sha256:bb","r.io/other@sha256:aa","r.io/other@sha256:bb"]},
 {"Id":"two","Names":["localhost/two:latest"]}
]`
	e := testEngine(t, t.TempDir(), nil)
	e.run = func(_ context.Context, _ []byte, _ string, args ...string) ([]byte, error) {
		switch line := strings.Join(args, " "); line {
		case "ps --all --format json":
			return []byte(containers), nil
		case "image ls --format json":
			return []byte(images), nil
		default:
			t.Errorf("podman was asked to %q", line)
			return nil, nil
		}
	}
	got, err := e.ImageDigests(t.Context())
	want := map[string][]string{"app1": {"sha256:aa", "sha256:bb"}, "app2": nil, "app3": {"sha256:aa", "sha256:bb"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("ImageDigests = %v, %v; want %v", got, err, want)
	}

	e.run = func(context.Context, []byte, string, ...string) ([]byte, error) {
		return []byte("Error: no storage\n"), errors.New("exit status 125")
	}
	if _, err := e.ImageDigests(t.Context()); err == nil || err.Error() != "list the containers: Error: no storage" {
		t.Errorf("ImageDigests with a Podman that fails = %v", err)
	}
}
