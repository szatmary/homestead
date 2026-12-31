package imagebuild

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/imagebuild/imagebuildtest"
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/ociregistry/ociregistrytest"
	"github.com/szatmary/homestead/internal/podmancmd"
	"github.com/szatmary/homestead/internal/registry"
)

const (
	rmCall     = "rm --force --time=0 --volumes --ignore homestead-build"
	createCall = "create --name homestead-build --userns=auto:size=65536 --log-driver=none " + BuilderImage +
		" buildah build --platform=linux/" + runtime.GOARCH + " --storage-driver=vfs --isolation=chroot --disable-compression=false --tag oci:/out /srv"
	kernelCall  = "info --format {{.Host.Kernel}}"
	copyInCall  = "cp - homestead-build:/srv"
	startCall   = "start --attach homestead-build"
	copyOutCall = "cp homestead-build:/out -"
)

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
	return serve(t, ociregistry.New(ociregistrytest.Folder(t.TempDir()), clock.Real(), slog.New(slog.DiscardHandler)))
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
	podman := &imagebuildtest.Podman{Out: imagebuildtest.Layout, Start: func(_ context.Context, c podmancmd.Command) error {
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
	digest, err := New(podman, client, slog.New(slog.DiscardHandler)).Build(t.Context(), app, strings.NewReader("the folder"), &log)
	if err != nil {
		t.Fatal(err)
	}
	if digest != imagebuildtest.Digest(imagebuildtest.Manifest) {
		t.Errorf("Build = %s, want the manifest's digest %s", digest, imagebuildtest.Digest(imagebuildtest.Manifest))
	}
	wantCalls(t, podman.Calls(), rmCall, createCall, copyInCall, startCall, copyOutCall, rmCall)
	if podman.Src() != "the folder" {
		t.Errorf("copied in %q, want the folder sent", podman.Src())
	}
	for path, want := range map[string]string{
		"/v2/_catalog":               `{"repositories":["team/app"]}`,
		"/v2/team/app/tags/list":     `{"name":"team/app","tags":["1.0"]}`,
		"/v2/team/app/manifests/1.0": imagebuildtest.Manifest,
		"/v2/team/app/blobs/" + imagebuildtest.Digest(imagebuildtest.Config): imagebuildtest.Config,
		"/v2/team/app/blobs/" + imagebuildtest.Digest(imagebuildtest.Layer):  imagebuildtest.Layer,
	} {
		if got := get(t, client, path); got != want {
			t.Errorf("GET %s = %s, want %s", path, got, want)
		}
	}
}

// An image that is in the registry is built, though its container's removal
// then fails: that is logged, and the next build removes the container.
func TestFailedRemovalIsNoFailedBuild(t *testing.T) {
	podman := &imagebuildtest.Podman{Out: imagebuildtest.Layout}
	runner := runnerFunc(func(ctx context.Context, c podmancmd.Command) error {
		if err := podman.Run(ctx, c); err != nil {
			return err
		}
		if len(podman.Calls()) > 1 && c.Args[0] == "rm" {
			return imagebuildtest.ExitStatus(125)
		}
		return nil
	})
	var logged bytes.Buffer
	digest, err := New(runner, newRegistry(t), slog.New(slog.NewTextHandler(&logged, nil))).Build(t.Context(), app, strings.NewReader(""), io.Discard)
	if err != nil || digest != imagebuildtest.Digest(imagebuildtest.Manifest) {
		t.Errorf("Build = %q, %v, want the image built", digest, err)
	}
	if !strings.Contains(logged.String(), "remove the builder") {
		t.Errorf("the log is %q, want the removal's failure", logged.String())
	}
}

func TestFailedBuildUploadsNothing(t *testing.T) {
	podman := &imagebuildtest.Podman{Out: imagebuildtest.Layout, Start: func(_ context.Context, c podmancmd.Command) error {
		io.WriteString(c.Stdout, "STEP 1/1\n"+strings.Repeat("x", maxLine)+"\n")
		io.WriteString(c.Stderr, "Error: no such")
		io.WriteString(c.Stderr, " file\n")
		return imagebuildtest.ExitStatus(7)
	}}
	client := newRegistry(t)
	var log bytes.Buffer
	_, err := New(podman, client, slog.New(slog.DiscardHandler)).Build(t.Context(), app, strings.NewReader(""), &log)
	if !podmancmd.ExitedWith(err, 7) || !strings.Contains(err.Error(), "the build failed") {
		t.Errorf("Build = %v, want the build's failure", err)
	}
	if f, ok := errors.AsType[*FailedError](err); !ok || f.Line != "Error: no such file" {
		t.Errorf("Build = %#v, want a FailedError with the build's last line", err)
	}
	if !strings.HasSuffix(log.String(), "Error: no such file\n") {
		t.Errorf("the log is %q, want it to end with why the build failed", log.String())
	}
	wantCalls(t, podman.Calls(), rmCall, createCall, copyInCall, startCall, rmCall)
	wantNoImage(t, client)
}

// The upload that ends as its client goes away fails the copy, and so the
// build: half a folder is never built.
func TestCutOffUploadIsNotBuilt(t *testing.T) {
	podman := &imagebuildtest.Podman{Out: imagebuildtest.Layout}
	gone := errors.New("the client went away")
	src, w := io.Pipe()
	w.CloseWithError(gone)
	if _, err := New(podman, newRegistry(t), slog.New(slog.DiscardHandler)).Build(t.Context(), app, src, io.Discard); !errors.Is(err, gone) {
		t.Errorf("Build = %v, want %v", err, gone)
	}
	wantCalls(t, podman.Calls(), rmCall, createCall, copyInCall, rmCall)
}

// A copy of the image that fails, even once all of the layout was read,
// names no image in the registry.
func TestFailedCopyOutNamesNoImage(t *testing.T) {
	podman := &imagebuildtest.Podman{Out: func(w io.Writer) error {
		if err := imagebuildtest.Layout(w); err != nil {
			return err
		}
		return imagebuildtest.ExitStatus(125)
	}}
	client := newRegistry(t)
	if _, err := New(podman, client, slog.New(slog.DiscardHandler)).Build(t.Context(), app, strings.NewReader(""), io.Discard); !podmancmd.ExitedWith(err, 125) {
		t.Errorf("Build = %v, want podman's failure", err)
	}
	wantNoImage(t, client)
}

// A build writes its image's index as it likes. A digest in it that is a
// path would lead the daemon's own calls elsewhere on the services' port,
// whose mux redirects a path with ".." to where it leads.
func TestIndexCantSteerTheDaemonsCalls(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle("/v2/", ociregistry.New(ociregistrytest.Folder(t.TempDir()), clock.Real(), slog.New(slog.DiscardHandler)))
	mux.HandleFunc("/elsewhere", func(w http.ResponseWriter, _ *http.Request) {
		t.Error("the build's index led the daemon to /elsewhere")
		io.WriteString(w, imagebuildtest.Manifest)
	})
	client := serve(t, mux)
	podman := &imagebuildtest.Podman{Out: func(w io.Writer) error {
		return imagebuildtest.LayoutOf(w, imagebuildtest.Manifest, "../../../../elsewhere")
	}}
	if _, err := New(podman, client, slog.New(slog.DiscardHandler)).Build(t.Context(), app, strings.NewReader(""), io.Discard); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Errorf("Build = %v, want the digest refused", err)
	}
	wantNoImage(t, client)
}

// A manifest too large to be read whole is refused, not cut short.
func TestManifestCutShortIsRefused(t *testing.T) {
	large := imagebuildtest.Manifest + strings.Repeat(" ", maxAnswer)
	podman := &imagebuildtest.Podman{Out: func(w io.Writer) error { return imagebuildtest.LayoutOf(w, large, imagebuildtest.Digest(large)) }}
	client := newRegistry(t)
	if _, err := New(podman, client, slog.New(slog.DiscardHandler)).Build(t.Context(), app, strings.NewReader(""), io.Discard); err == nil {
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
		if _, err := New(hung, nil, slog.New(slog.DiscardHandler)).Build(t.Context(), app, strings.NewReader(""), io.Discard); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Build = %v, want the removal timed out", err)
		}
		if took := time.Since(start); took != removeTimeout {
			t.Errorf("the hung removal took %v, want %v", took, removeTimeout)
		}
	})
}

// A registry that refuses a blob ends the build with what it said.
func TestRefusedUploadFailsTheBuild(t *testing.T) {
	podman := &imagebuildtest.Podman{Out: imagebuildtest.Layout}
	client := serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "the disk is full", http.StatusInsufficientStorage)
	}))
	_, err := New(podman, client, slog.New(slog.DiscardHandler)).Build(t.Context(), app, strings.NewReader(""), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "the disk is full") {
		t.Errorf("Build = %v, want what the registry said", err)
	}
	if calls := podman.Calls(); calls[len(calls)-1] != rmCall {
		t.Errorf("podman's calls %q don't end with the container's removal", calls)
	}
}

// The client going away ends the build, and its container is still removed.
func TestCancelledBuildRemovesItsContainer(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	podman := &imagebuildtest.Podman{Start: func(ctx context.Context, _ podmancmd.Command) error {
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
	if _, err := New(runner, client, slog.New(slog.DiscardHandler)).Build(ctx, app, strings.NewReader(""), io.Discard); !errors.Is(err, context.Canceled) {
		t.Errorf("Build = %v, want it cancelled", err)
	}
	if !removed {
		t.Errorf("podman's calls %q don't end with the container removed", podman.Calls())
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
		podman := &imagebuildtest.Podman{Start: func(context.Context, podmancmd.Command) error {
			<-release
			return imagebuildtest.ExitStatus(1)
		}}
		b := New(podman, nil, slog.New(slog.DiscardHandler)) // no build here gets as far as the registry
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
		wantCalls(t, podman.Calls(), one[:4]...)
		release <- struct{}{}
		<-first
		synctest.Wait()
		wantCalls(t, podman.Calls(), slices.Concat(one, one[:4])...)
		release <- struct{}{}
		<-second
		wantCalls(t, podman.Calls(), slices.Concat(one, one)...)
	})
}

// foreign is app for the CPU type that this machine isn't.
func foreign() Request {
	req := app
	req.Platform = "linux/amd64"
	if app.Platform == req.Platform {
		req.Platform = "linux/arm64"
	}
	return req
}

// Builds of one image for two CPU types, asked for at once on one machine,
// put each type's image under its own tag.
func TestTwoPlatformsAtOnceStayApart(t *testing.T) {
	var platform string // of the container that exists; the Builder runs one at a time
	podman := &imagebuildtest.Podman{Out: func(w io.Writer) error {
		manifest := imagebuildtest.Manifest + platform
		return imagebuildtest.LayoutOf(w, manifest, imagebuildtest.Digest(manifest))
	}}
	runner := runnerFunc(func(ctx context.Context, c podmancmd.Command) error {
		for _, arg := range c.Args {
			if p, ok := strings.CutPrefix(arg, "--platform="); ok {
				platform = p
			}
		}
		return podman.Run(ctx, c)
	})
	var images []string // the manifest that each tag is put with
	client := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			io.WriteString(w, imagebuildtest.Manifest+platform)
		case r.Method == http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			images = append(images, path.Base(r.URL.Path)+" "+string(body))
			w.WriteHeader(http.StatusCreated)
		default:
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusCreated)
		}
	}))
	b := New(runner, client, slog.New(slog.DiscardHandler))
	var builds sync.WaitGroup
	var want []string
	for _, req := range []Request{app, foreign()} {
		req.Tag = "_building-" + strings.TrimPrefix(req.Platform, "linux/")
		want = append(want, req.Tag+" "+imagebuildtest.Manifest+req.Platform)
		builds.Go(func() {
			digest, err := b.Build(t.Context(), req, strings.NewReader(""), io.Discard)
			if err != nil || digest != imagebuildtest.Digest(imagebuildtest.Manifest+req.Platform) {
				t.Errorf("Build for %s = %s, %v; want its own image", req.Platform, digest, err)
			}
		})
	}
	builds.Wait()
	slices.Sort(images)
	slices.Sort(want)
	if !slices.Equal(images, want) {
		t.Errorf("the registry was given %q, want %q", images, want)
	}
}

// A step of a build for the other CPU type that this machine can't run says
// what is missing, if the kernel is too old for it. Any other failure keeps
// the build's last line.
func TestStepThatNeedsEmulation(t *testing.T) {
	const (
		cannotRun = "process failed to start with error: fork/exec /bin/sh: exec format error\n" +
			"process exited with error: exec: not started\n" +
			"subprocess exited with status 1\n"
		last = "Error: building at STEP \"RUN make\": while running runtime: exit status 1"
		want = "needs emulation: Linux 6.7 or later"
	)
	for name, c := range map[string]struct {
		req          Request
		kernel, step string
		want         string
		asked        bool // for the kernel's version
	}{
		"an old kernel":             {foreign(), "6.1.0-13-arm64", cannotRun, want, true},
		"the last kernel without":   {foreign(), "6.6.99", cannotRun, want, true},
		"a long step":               {foreign(), "5.15.0", cannotRun + strings.Repeat("x", 2*maxLine) + "\n", want, true},
		"a long step before":        {foreign(), "5.15.0", strings.Repeat("x", 2*maxLine) + "\n" + cannotRun, want, true},
		"the first kernel with":     {foreign(), "6.7.0", cannotRun, last, true},
		"a newer major version":     {foreign(), "7.0.1", cannotRun, last, true},
		"a step that prints alike":  {foreign(), "6.1.0", "process failed to start with error: fork/exec ./app: exec format error\nmake: *** Error 1\n", last, false},
		"a step that fails":         {foreign(), "6.1.0", "make: *** no rule\nsubprocess exited with status 2\n", last, false},
		"a program the step starts": {foreign(), "6.1.0", "/bin/sh: ./app: Exec format error\nsubprocess exited with status 126\n", last, false},
		"this machine's own type":   {app, "6.1.0", cannotRun, last, false},
	} {
		t.Run(name, func(t *testing.T) {
			output := c.step + last + "\n"
			// The output comes line by line, in pieces that end anywhere, or whole.
			for how, pieces := range map[string][]string{
				"by line": strings.SplitAfter(output, "\n"),
				"by byte": strings.Split(output, ""),
				"whole":   {output},
			} {
				podman := &imagebuildtest.Podman{Kernel: c.kernel, Start: func(_ context.Context, cmd podmancmd.Command) error {
					for _, piece := range pieces {
						io.WriteString(cmd.Stderr, piece)
					}
					return imagebuildtest.ExitStatus(1)
				}}
				_, err := New(podman, nil, slog.New(slog.DiscardHandler)).Build(t.Context(), c.req, strings.NewReader(""), io.Discard)
				if f, ok := errors.AsType[*FailedError](err); !ok || f.Line != c.want {
					t.Errorf("%s: Build = %v, want it to say %q", how, err, c.want)
				}
				if got := slices.Contains(podman.Calls(), kernelCall); got != c.asked {
					t.Errorf("%s: the kernel's version was asked for: %v, want %v", how, got, c.asked)
				}
			}
		})
	}
}

// What can't be built is refused before podman runs.
func TestBadRequestsAreRefused(t *testing.T) {
	for name, change := range map[string]func(*Request){
		"name":           func(r *Request) { r.Repository = "Team/App" },
		"tag":            func(r *Request) { r.Tag = "a b" },
		"no tag":         func(r *Request) { r.Tag = "" },
		"no platform":    func(r *Request) { r.Platform = "" },
		"two platforms":  func(r *Request) { r.Platform = "linux/amd64,linux/arm64" },
		"another system": func(r *Request) { r.Platform = "windows/amd64" },
	} {
		req := app
		change(&req)
		podman := &imagebuildtest.Podman{}
		if _, err := New(podman, nil, slog.New(slog.DiscardHandler)).Build(t.Context(), req, strings.NewReader(""), io.Discard); err == nil {
			t.Errorf("%s: Build(%+v) succeeded, want it refused", name, req)
		}
		wantCalls(t, podman.Calls())
	}
}
