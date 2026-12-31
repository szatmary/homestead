package recipes_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/ociregistry/ociregistrytest"
	"github.com/szatmary/homestead/internal/recipes"
	"github.com/szatmary/homestead/internal/registry"
)

const commit = "abc1234abc1234abc1234abc1234abc1234abc12"

// repository is a recipe's repository, in memory.
type repository struct {
	platforms []string
	// fetch, if set, is what Fetch does.
	fetch func() error

	mu    sync.Mutex
	saved []*pb.RecipeBuild
	logs  [][]byte
}

func (r *repository) Resolve(_ context.Context, _, ref string) (string, []string, error) {
	if strings.HasPrefix(ref, "refs/") {
		return commit, r.platforms, nil
	}
	return ref, r.platforms, nil
}

func (r *repository) Fetch(context.Context, string) error {
	if r.fetch == nil {
		return nil
	}
	return r.fetch()
}

func (r *repository) Archive(context.Context, string, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("the folder")), nil
}

func (r *repository) Save(_ context.Context, _ string, build *pb.RecipeBuild, log []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.saved = append(r.saved, build)
	r.logs = append(r.logs, log)
	return nil
}

func (r *repository) records() []*pb.RecipeBuild {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.saved)
}

// fixture is Builds over a real registry, with build machines of arches.
type fixture struct {
	t        *testing.T
	repo     *repository
	arches   []string
	clock    *clock.Fake
	registry *ociregistry.Server
	client   *http.Client
	url      string
	builds   *recipes.Builds
	// build, if set, runs before each platform's image is pushed.
	build func(platform string, log io.Writer) error
}

type toServer struct{ host string }

func (s toServer) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host, req.Host = "http", s.host, ""
	return http.DefaultTransport.RoundTrip(req)
}

func newFixture(t *testing.T, arches ...string) *fixture {
	t.Helper()
	// The registry ages its files by their real times: the fake clock starts
	// at the real one.
	f := &fixture{t: t, repo: &repository{}, arches: arches, clock: clock.NewFake(time.Now())}
	f.registry = ociregistry.New(ociregistrytest.Folder(t.TempDir()), f.clock, slog.New(slog.DiscardHandler))
	srv := httptest.NewServer(f.registry)
	t.Cleanup(srv.Close)
	f.url = srv.URL
	f.client = &http.Client{Transport: toServer{strings.TrimPrefix(srv.URL, "http://")}}
	ctx, cancel := context.WithCancel(context.Background())
	f.builds = recipes.New(ctx, recipes.Config{
		Repos:  f.repo,
		Arches: func() ([]string, error) { return f.arches, nil },
		Build: func(_ context.Context, repo, tag, platform string, src io.ReadCloser, log io.Writer) (string, error) {
			if f.build != nil {
				if err := f.build(platform, log); err != nil {
					return "", err
				}
			}
			arch := strings.TrimPrefix(platform, "linux/")
			return f.push(repo, tag, arch), nil
		},
		Registry: f.client,
		Clock:    f.clock,
		Log:      slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() {
		cancel()
		f.builds.Wait()
	})
	return f
}

func (f *fixture) send(method, path, contentType string, body []byte) (int, []byte) {
	req, err := http.NewRequest(method, f.url+path, bytes.NewReader(body))
	if err != nil {
		f.t.Error(err)
		return 0, nil
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", registry.AcceptManifests)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Error(err)
		return 0, nil
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Error(err)
	}
	return resp.StatusCode, got
}

// push puts an image for arch in repo under tag, and returns its digest.
func (f *fixture) push(repo, tag, arch string) string {
	blob := func(content string) string {
		digest := fmt.Sprintf("sha256:%x", sha256Of(content))
		if status, body := f.send(http.MethodPost, "/v2/"+repo+"/blobs/uploads/?digest="+digest, "application/octet-stream", []byte(content)); status != http.StatusCreated {
			f.t.Errorf("push a blob: %d %s", status, body)
		}
		return digest
	}
	config := fmt.Sprintf(`{"os":"linux","architecture":%q}`, arch)
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"digest":%q,"size":%d},"layers":[{"digest":%q,"size":5}]}`,
		registry.OCIManifest, blob(config), len(config), blob("layer"))
	if status, body := f.send(http.MethodPut, "/v2/"+repo+"/manifests/"+tag, registry.OCIManifest, []byte(manifest)); status != http.StatusCreated {
		f.t.Errorf("push a manifest: %d %s", status, body)
	}
	return fmt.Sprintf("sha256:%x", sha256Of(manifest))
}

func (f *fixture) tags(repo string) []string {
	_, body := f.send(http.MethodGet, "/v2/"+repo+"/tags/list", "", nil)
	var list struct{ Tags []string }
	_ = json.Unmarshal(body, &list)
	slices.Sort(list.Tags)
	return list.Tags
}

// run queues a build of ref, and returns it ended.
func (f *fixture) run(ref string) *pb.RecipeBuild {
	f.t.Helper()
	got, err := f.builds.Queue("team/app", ref, commit).Follow(f.t.Context(), io.Discard)
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}

func (f *fixture) platformsOf(tag string) []string {
	f.t.Helper()
	platforms, err := (&registry.Client{HTTP: http.DefaultClient, Scheme: "http"}).Platforms(f.t.Context(), strings.TrimPrefix(f.url, "http://")+"/team/app:"+tag)
	if err != nil {
		f.t.Fatal(err)
	}
	var out []string
	for _, p := range platforms {
		out = append(out, p.OS+"/"+p.Arch)
	}
	return out
}

func wantBuilt(t *testing.T, got *pb.RecipeBuild, tag string) {
	t.Helper()
	if got.GetState() != pb.RecipeBuild_STATE_BUILT || got.GetTag() != tag || got.GetError() != "" {
		t.Errorf("the build = %v, want it built as %s", got, tag)
	}
}

func TestBuildWritesIndexForEachArch(t *testing.T) {
	f := newFixture(t, "amd64", "arm64")
	wantBuilt(t, f.run("refs/heads/main"), "abc1234")
	if got, want := f.platformsOf("abc1234"), []string{"linux/amd64", "linux/arm64"}; !slices.Equal(got, want) {
		t.Errorf("platforms = %v, want %v", got, want)
	}
	if got := f.tags("team/app"); !slices.Equal(got, []string{"abc1234"}) {
		t.Errorf("tags = %v, want the image's alone", got)
	}
	saved := f.repo.records()
	if len(saved) != 2 || saved[0].GetState() != pb.RecipeBuild_STATE_RUNNING || saved[1].GetState() != pb.RecipeBuild_STATE_BUILT {
		t.Errorf("saved %v, want the build as it started and as it ended", saved)
	}
}

func TestPlatformsFileLimitsBuild(t *testing.T) {
	f := newFixture(t, "amd64", "arm64")
	f.repo.platforms = []string{"linux/arm64"}
	wantBuilt(t, f.run("refs/heads/main"), "abc1234")
	if got, want := f.platformsOf("abc1234"), []string{"linux/arm64"}; !slices.Equal(got, want) {
		t.Errorf("platforms = %v, want %v", got, want)
	}
}

func TestRebuildGetsNewTag(t *testing.T) {
	f := newFixture(t, "arm64")
	wantBuilt(t, f.run("refs/heads/main"), "abc1234")
	wantBuilt(t, f.run("refs/heads/main"), "abc1234-2")
	wantBuilt(t, f.run("refs/heads/main"), "abc1234-3")
}

func TestGitTagNamesImage(t *testing.T) {
	f := newFixture(t, "arm64")
	wantBuilt(t, f.run("refs/tags/v1.0"), "v1.0")
	for _, ref := range []string{"refs/tags/release/1", "refs/tags/_building-arm64"} {
		if got := f.run(ref); got.GetState() != pb.RecipeBuild_STATE_FAILED {
			t.Errorf("a build of %s = %v, want it failed", ref, got)
		}
	}
	if got := f.tags("team/app"); !slices.Equal(got, []string{"v1.0"}) {
		t.Errorf("tags = %v, want v1.0 alone", got)
	}
}

func TestFailedSecondPlatformLeavesNoTag(t *testing.T) {
	f := newFixture(t, "amd64", "arm64")
	f.build = func(platform string, log io.Writer) error {
		if platform == "linux/arm64" {
			_, _ = io.WriteString(log, "Error: exit status 1\n")
			return connect.NewError(connect.CodeAborted, "Error: exit status 1")
		}
		return nil
	}
	got := f.run("refs/heads/main")
	if got.GetState() != pb.RecipeBuild_STATE_FAILED || got.GetError() != "Error: exit status 1" {
		t.Errorf("the build = %v, want it failed with its last line", got)
	}
	if got := f.tags("team/app"); len(got) != 0 {
		t.Errorf("tags = %v, want none", got)
	}
}

func TestNoNodeForArch(t *testing.T) {
	f := newFixture(t, "arm64")
	f.repo.platforms = []string{"linux/amd64"}
	f.build = func(string, io.Writer) error {
		return connect.NewError(connect.CodeFailedPrecondition, "no amd64 node can build")
	}
	if got := f.run("refs/heads/main"); got.GetError() != "no amd64 node can build" {
		t.Errorf("the build = %v, want it to say no node can", got)
	}
	for _, platforms := range [][]string{nil, {"linux/amd64"}} {
		f = newFixture(t)
		f.repo.platforms = platforms
		if got := f.run("refs/heads/main"); got.GetError() != "no node can build" {
			t.Errorf("with no build machine, the build for the platforms %q = %v", platforms, got)
		}
	}
}

func TestSweepDuringBuildKeepsFirstPlatform(t *testing.T) {
	f := newFixture(t, "amd64", "arm64")
	f.build = func(platform string, _ io.Writer) error {
		if platform == "linux/arm64" {
			f.clock.Advance(2 * ociregistry.BlobGrace)
			return f.registry.Sweep(context.Background(), nil)
		}
		return nil
	}
	wantBuilt(t, f.run("refs/heads/main"), "abc1234")
	if got := f.platformsOf("abc1234"); len(got) != 2 {
		t.Errorf("platforms = %v, want both", got)
	}
}

func TestQueueRunsInOrder(t *testing.T) {
	f := newFixture(t, "arm64")
	release := make(chan struct{})
	var mu sync.Mutex
	running, most := 0, 0
	f.build = func(string, io.Writer) error {
		mu.Lock()
		running++
		most = max(most, running)
		mu.Unlock()
		<-release
		mu.Lock()
		defer mu.Unlock()
		running--
		return nil
	}
	first := f.builds.Queue("team/app", "refs/tags/one", commit)
	second := f.builds.Queue("team/app", "refs/tags/two", commit)
	if current, ok := f.builds.Current("team/app"); !ok || current != first {
		t.Errorf("Current = %v, %v; want the first", current, ok)
	}
	close(release)
	for i, b := range []*recipes.Build{first, second} {
		got, err := b.Follow(t.Context(), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		wantBuilt(t, got, []string{"one", "two"}[i])
	}
	if most != 1 {
		t.Errorf("%d builds of one recipe ran at once", most)
	}
}

func TestLogKeepsItsEnd(t *testing.T) {
	f := newFixture(t, "arm64")
	f.build = func(_ string, log io.Writer) error {
		for range 3 {
			_, _ = log.Write(bytes.Repeat([]byte("x"), 512<<10))
		}
		_, _ = io.WriteString(log, "the end")
		return errors.New("failed")
	}
	f.run("refs/heads/main")
	f.builds.Wait()
	last := f.repo.logs[len(f.repo.logs)-1]
	if len(last) != 1<<20 || !bytes.HasSuffix(last, []byte("the end")) {
		t.Errorf("the log kept is %d bytes, want the last MiB", len(last))
	}
}

func sha256Of(s string) [32]byte { return sha256.Sum256([]byte(s)) }

// As the node stops leading, the build under way and those waiting end
// interrupted, and neither is saved as ended.
func TestStoppingInterruptsBuilds(t *testing.T) {
	repo := &repository{platforms: []string{"linux/arm64"}}
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	builds := recipes.New(ctx, recipes.Config{
		Repos:  repo,
		Arches: func() ([]string, error) { return []string{"arm64"}, nil },
		Build: func(ctx context.Context, _, _, _ string, _ io.ReadCloser, _ io.Writer) (string, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		},
		Registry: &http.Client{Transport: toServer{strings.TrimPrefix(srv.URL, "http://")}},
		Clock:    clock.Real(),
		Log:      slog.New(slog.DiscardHandler),
	})
	first := builds.Queue("team/app", "refs/heads/main", commit)
	second := builds.Queue("team/app", "refs/tags/v2", commit)
	<-started
	cancel()
	builds.Wait()
	for _, b := range []*recipes.Build{first, second} {
		if got := b.Record(); got.GetState() != pb.RecipeBuild_STATE_INTERRUPTED {
			t.Errorf("the build = %v, want it interrupted", got)
		}
	}
	if saved := repo.records(); len(saved) != 1 || saved[0].GetState() != pb.RecipeBuild_STATE_RUNNING {
		t.Errorf("saved %v, want the first as it started alone", saved)
	}
}

// A build queued with no commit fetches the recipe first, and builds what
// its ref names then; a fetch that fails fails the build, saying why.
func TestQueueWithNoCommitFetches(t *testing.T) {
	f := newFixture(t, "amd64")
	fetched := 0
	f.repo.fetch = func() error { fetched++; return nil }
	got, err := f.builds.Queue("team/app", "refs/heads/main", "").Follow(t.Context(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	wantBuilt(t, got, "abc1234")
	if fetched != 1 || got.GetCommit() != commit {
		t.Errorf("fetched %d times, and built %q; want once, and %s", fetched, got.GetCommit(), commit)
	}
	f.repo.fetch = func() error { return connect.NewError(connect.CodeFailedPrecondition, "access denied") }
	got, err = f.builds.Queue("team/app", "refs/heads/main", "").Follow(t.Context(), io.Discard)
	if err != nil || got.GetState() != pb.RecipeBuild_STATE_FAILED || got.GetError() != "access denied" {
		t.Errorf("the build = %v, %v; want it failed, with the fetch's words", got, err)
	}
}
