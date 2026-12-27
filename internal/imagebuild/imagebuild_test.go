package imagebuild

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/podmancmd"
	"github.com/szatmary/homestead/internal/registry"
)

// exitStatus is the error of a podman that exited with a status other than 0.
type exitStatus int

func (e exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func (e exitStatus) ExitCode() int { return int(e) }

// fakePodman does nothing and succeeds, but where a test sets what a call
// does. It records every call.
type fakePodman struct {
	start func(ctx context.Context, c podmancmd.Command) error // the build
	out   func(w io.Writer) error                              // the copy of /out

	mu    sync.Mutex
	calls []string
	src   string // what was copied in
}

func (f *fakePodman) Run(ctx context.Context, c podmancmd.Command) error {
	line := strings.Join(c.Args, " ")
	f.mu.Lock()
	f.calls = append(f.calls, line)
	f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	switch {
	case strings.HasPrefix(line, "cp - "):
		src, err := io.ReadAll(c.Stdin)
		f.src = string(src)
		return err
	case strings.HasPrefix(line, "create "):
		fmt.Fprintln(c.Stdout, "0123abcd")
		fmt.Fprintln(c.Stderr, "pulling the builder")
	case strings.HasPrefix(line, "start ") && f.start != nil:
		return f.start(ctx, c)
	case strings.HasPrefix(line, "cp homestead-build:") && f.out != nil:
		return f.out(c.Stdout)
	}
	return nil
}

// lines returns the calls so far.
func (f *fakePodman) lines() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

const (
	rmCall     = "rm --force --time=0 --volumes --ignore homestead-build"
	createCall = "create --name homestead-build --userns=auto:size=65536 --log-driver=none " + builderImage +
		" buildah build --storage-driver=vfs --isolation=chroot --disable-compression=false --tag oci:/out /srv"
	copyInCall  = "cp - homestead-build:/srv"
	startCall   = "start --attach homestead-build"
	copyOutCall = "cp homestead-build:/out -"
)

func digestOf(s string) string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(s))) }

// A test image: a configuration, a layer, and the manifest that names them.
const (
	config = `{"os":"linux"}`
	layer  = "the layer"
)

var manifest = fmt.Sprintf(`{"schemaVersion":2,"config":{"digest":%q},"layers":[{"digest":%q}]}`, digestOf(config), digestOf(layer))

// layout writes the test image to w as podman copies /out.
func layout(w io.Writer) error { return layoutOf(w, manifest, digestOf(manifest)) }

// layoutOf writes to w a tar of an OCI layout, its blobs before its index:
// the test image's, with manifest, whose index names the image digest.
func layoutOf(w io.Writer, manifest, digest string) error {
	tw := tar.NewWriter(w)
	tw.WriteHeader(&tar.Header{Name: "out/blobs/sha256", Typeflag: tar.TypeDir, Mode: 0o755})
	file := func(name, content string) {
		tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))})
		io.WriteString(tw, content)
	}
	for _, b := range []string{config, layer, manifest} {
		file("out/blobs/sha256/"+strings.TrimPrefix(digestOf(b), "sha256:"), b)
	}
	file("out/index.json", fmt.Sprintf(`{"schemaVersion":2,"manifests":[{"mediaType":%q,"digest":%q}]}`, registry.OCIManifest, digest))
	file("out/oci-layout", `{"imageLayoutVersion":"1.0.0"}`)
	return tw.Close()
}

// toServer is a client's transport that sends every call to the server at
// addr, which stands for the cluster's registry.
type toServer struct{ addr string }

func (s toServer) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != registry.ClusterHost {
		return nil, fmt.Errorf("a call of %s, not of the cluster's registry", req.URL)
	}
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = "http", s.addr
	return http.DefaultTransport.RoundTrip(req)
}

// serve returns a client of h, as the cluster's registry.
func serve(t *testing.T, h http.Handler) *http.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &http.Client{Transport: toServer{srv.Listener.Addr().String()}}
}

func newRegistry(t *testing.T) *http.Client {
	return serve(t, ociregistry.New(folder(t.TempDir()), clock.Real(), slog.New(slog.DiscardHandler)))
}

// get returns what the registry answers GET path with.
func get(t *testing.T, client *http.Client, path string) string {
	t.Helper()
	resp, err := client.Get("https://" + registry.ClusterHost + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(body))
}

func wantNoImage(t *testing.T, client *http.Client) {
	t.Helper()
	if got, want := get(t, client, "/v2/_catalog"), `{"repositories":[]}`; got != want {
		t.Errorf("the registry lists %s, want %s", got, want)
	}
}

func wantCalls(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("podman ran\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

var app = Request{Repository: "team/app", Tag: "1.0", Platform: "linux/" + runtime.GOARCH}

// A build runs in a container of its own, its output comes as it runs, and
// the image it leaves in /out is in the registry under the asked name.
func TestBuildPutsTheImageInTheRegistry(t *testing.T) {
	var log bytes.Buffer
	podman := &fakePodman{out: layout, start: func(_ context.Context, c podmancmd.Command) error {
		if got := log.String(); got != "pulling the builder\n" {
			t.Errorf("as the build starts the log is %q, want the builder's pull", got)
		}
		io.WriteString(c.Stdout, "STEP 1/1\n")
		io.WriteString(c.Stderr, "a warning\n")
		if !strings.HasSuffix(log.String(), "STEP 1/1\na warning\n") {
			t.Errorf("while the build runs the log is %q, want its output so far", log.String())
		}
		return nil
	}}
	client := newRegistry(t)
	digest, err := New(podman, client).Build(t.Context(), app, strings.NewReader("the folder"), &log)
	if err != nil {
		t.Fatal(err)
	}
	if digest != digestOf(manifest) {
		t.Errorf("Build = %s, want the manifest's digest %s", digest, digestOf(manifest))
	}
	wantCalls(t, podman.lines(), rmCall, createCall, copyInCall, startCall, copyOutCall, rmCall)
	if podman.src != "the folder" {
		t.Errorf("copied in %q, want the folder sent", podman.src)
	}
	for path, want := range map[string]string{
		"/v2/_catalog":                           `{"repositories":["team/app"]}`,
		"/v2/team/app/tags/list":                 `{"name":"team/app","tags":["1.0"]}`,
		"/v2/team/app/manifests/1.0":             manifest,
		"/v2/team/app/blobs/" + digestOf(config): config,
		"/v2/team/app/blobs/" + digestOf(layer):  layer,
	} {
		if got := get(t, client, path); got != want {
			t.Errorf("GET %s = %s, want %s", path, got, want)
		}
	}
}

func TestFailedBuildUploadsNothing(t *testing.T) {
	podman := &fakePodman{out: layout, start: func(_ context.Context, c podmancmd.Command) error {
		io.WriteString(c.Stderr, "Error: no such file\n")
		return exitStatus(7)
	}}
	client := newRegistry(t)
	var log bytes.Buffer
	_, err := New(podman, client).Build(t.Context(), app, strings.NewReader(""), &log)
	if !podmancmd.ExitedWith(err, 7) || !strings.Contains(err.Error(), "the build failed") {
		t.Errorf("Build = %v, want the build's failure", err)
	}
	if !strings.HasSuffix(log.String(), "Error: no such file\n") {
		t.Errorf("the log is %q, want it to end with why the build failed", log.String())
	}
	wantCalls(t, podman.lines(), rmCall, createCall, copyInCall, startCall, rmCall)
	wantNoImage(t, client)
}

// The upload that ends as its client goes away fails the copy, and so the
// build: half a folder is never built.
func TestCutOffUploadIsNotBuilt(t *testing.T) {
	podman := &fakePodman{out: layout}
	gone := errors.New("the client went away")
	src, w := io.Pipe()
	w.CloseWithError(gone)
	if _, err := New(podman, newRegistry(t)).Build(t.Context(), app, src, io.Discard); !errors.Is(err, gone) {
		t.Errorf("Build = %v, want %v", err, gone)
	}
	wantCalls(t, podman.lines(), rmCall, createCall, copyInCall, rmCall)
}

// A copy of the image that fails, even once all of the layout was read,
// names no image in the registry.
func TestFailedCopyOutNamesNoImage(t *testing.T) {
	podman := &fakePodman{out: func(w io.Writer) error {
		if err := layout(w); err != nil {
			return err
		}
		return exitStatus(125)
	}}
	client := newRegistry(t)
	if _, err := New(podman, client).Build(t.Context(), app, strings.NewReader(""), io.Discard); !podmancmd.ExitedWith(err, 125) {
		t.Errorf("Build = %v, want podman's failure", err)
	}
	wantNoImage(t, client)
}

// A build writes its image's index as it likes. A digest in it that is a
// path would lead the daemon's own calls elsewhere on the services' port,
// whose mux redirects a path with ".." to where it leads.
func TestIndexCantSteerTheDaemonsCalls(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle("/v2/", ociregistry.New(folder(t.TempDir()), clock.Real(), slog.New(slog.DiscardHandler)))
	mux.HandleFunc("/elsewhere", func(w http.ResponseWriter, _ *http.Request) {
		t.Error("the build's index led the daemon to /elsewhere")
		io.WriteString(w, manifest)
	})
	client := serve(t, mux)
	podman := &fakePodman{out: func(w io.Writer) error { return layoutOf(w, manifest, "../../../../elsewhere") }}
	if _, err := New(podman, client).Build(t.Context(), app, strings.NewReader(""), io.Discard); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Errorf("Build = %v, want the digest refused", err)
	}
	wantNoImage(t, client)
}

// A manifest too large to be read whole is refused, not cut short.
func TestManifestCutShortIsRefused(t *testing.T) {
	large := manifest + strings.Repeat(" ", maxAnswer)
	podman := &fakePodman{out: func(w io.Writer) error { return layoutOf(w, large, digestOf(large)) }}
	client := newRegistry(t)
	if _, err := New(podman, client).Build(t.Context(), app, strings.NewReader(""), io.Discard); err == nil {
		t.Error("Build of an image whose manifest is too large succeeded, want an error")
	}
	wantNoImage(t, client)
}

// A podman that hangs as it removes the container holds the node's builds
// for removeTimeout at most.
func TestHungRemovalEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hung := runnerFunc(func(ctx context.Context, _ podmancmd.Command) error {
			<-ctx.Done()
			return ctx.Err()
		})
		start := time.Now()
		if _, err := New(hung, nil).Build(t.Context(), app, strings.NewReader(""), io.Discard); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Build = %v, want the removal timed out", err)
		}
		if took := time.Since(start); took != removeTimeout {
			t.Errorf("the hung removal took %v, want %v", took, removeTimeout)
		}
	})
}

// A registry that refuses a blob ends the build with what it said.
func TestRefusedUploadFailsTheBuild(t *testing.T) {
	podman := &fakePodman{out: layout}
	client := serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "the disk is full", http.StatusInsufficientStorage)
	}))
	_, err := New(podman, client).Build(t.Context(), app, strings.NewReader(""), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "the disk is full") {
		t.Errorf("Build = %v, want what the registry said", err)
	}
	if calls := podman.lines(); calls[len(calls)-1] != rmCall {
		t.Errorf("podman's calls %q don't end with the container's removal", calls)
	}
}

// The client going away ends the build, and its container is still removed.
func TestCancelledBuildRemovesItsContainer(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	podman := &fakePodman{start: func(ctx context.Context, _ podmancmd.Command) error {
		cancel()
		<-ctx.Done()
		return ctx.Err()
	}}
	removed := false
	runner := runnerFunc(func(ctx context.Context, c podmancmd.Command) error {
		err := podman.Run(ctx, c)
		removed = c.Args[0] == "rm" && err == nil
		return err
	})
	client := newRegistry(t)
	if _, err := New(runner, client).Build(ctx, app, strings.NewReader(""), io.Discard); !errors.Is(err, context.Canceled) {
		t.Errorf("Build = %v, want it cancelled", err)
	}
	if !removed {
		t.Errorf("podman's calls %q don't end with the container removed", podman.lines())
	}
	wantNoImage(t, client)
}

type runnerFunc func(ctx context.Context, c podmancmd.Command) error

func (f runnerFunc) Run(ctx context.Context, c podmancmd.Command) error { return f(ctx, c) }

// One build runs at a time: a second starts once the first has removed its
// container, and one whose client goes away as it waits never starts.
func TestSecondBuildWaitsForTheFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		podman := &fakePodman{start: func(context.Context, podmancmd.Command) error {
			<-release
			return exitStatus(1)
		}}
		b := New(podman, nil) // no build here gets as far as the registry
		build := func(ctx context.Context) chan error {
			done := make(chan error, 1)
			go func() {
				_, err := b.Build(ctx, app, strings.NewReader(""), io.Discard)
				done <- err
			}()
			synctest.Wait()
			return done
		}
		first := build(t.Context())
		second := build(t.Context())
		ctx, cancel := context.WithCancel(t.Context())
		third := build(ctx)
		cancel()
		if err := <-third; !errors.Is(err, context.Canceled) {
			t.Errorf("the waiting build that was cancelled = %v, want it cancelled", err)
		}
		one := []string{rmCall, createCall, copyInCall, startCall, rmCall}
		wantCalls(t, podman.lines(), one[:4]...)
		release <- struct{}{}
		<-first
		synctest.Wait()
		wantCalls(t, podman.lines(), slices.Concat(one, one[:4])...)
		release <- struct{}{}
		<-second
		wantCalls(t, podman.lines(), slices.Concat(one, one)...)
	})
}

// What can't be built is refused before podman runs.
func TestBadRequestsAreRefused(t *testing.T) {
	other := "linux/arm64"
	if app.Platform == other {
		other = "linux/amd64"
	}
	for name, change := range map[string]func(*Request){
		"name":               func(r *Request) { r.Repository = "Team/App" },
		"tag":                func(r *Request) { r.Tag = "a b" },
		"no tag":             func(r *Request) { r.Tag = "" },
		"another CPU's type": func(r *Request) { r.Platform = other },
	} {
		req := app
		change(&req)
		podman := &fakePodman{}
		if _, err := New(podman, nil).Build(t.Context(), req, strings.NewReader(""), io.Discard); err == nil {
			t.Errorf("%s: Build(%+v) succeeded, want it refused", name, req)
		}
		wantCalls(t, podman.lines())
	}
}
