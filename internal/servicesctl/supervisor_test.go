package servicesctl

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/services"
	"github.com/szatmary/homestead/internal/workload"
)

// testBinary is what the binary these tests import holds, and testTag its
// tag: the first 16 hex digits of the sha256 of "abc".
const (
	testBinary = "abc"
	testTag    = "ba7816bf8f01cfea"
	testImage  = "localhost/homestead-services:" + testTag
	testCA     = "-----BEGIN CERTIFICATE-----\ncluster CA\n-----END CERTIFICATE-----\n"
)

// supervised is a Supervisor of these tests, with its fake Podman and the
// time it takes as now.
type supervised struct {
	*Supervisor
	podman *fakePodman
	now    time.Time
}

// newSupervised returns a Supervisor of a node whose data directory holds
// the cluster CA certificate, importing a binary, homestead-linux, that
// holds testBinary, through a fake Podman.
func newSupervised(t *testing.T) *supervised {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(nodefiles.CACertPath(dir), []byte(testCA), 0o644); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "homestead-linux")
	if err := os.WriteFile(binary, []byte(testBinary), 0o755); err != nil {
		t.Fatal(err)
	}
	fake := newFakePodman()
	s, err := New(dir, binary, fake, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	sv := &supervised{Supervisor: s, podman: fake, now: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
	s.now = func() time.Time { return sv.now }
	return sv
}

func TestImageTagIsTheBinarysHashPrefix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "homestead")
	if err := os.WriteFile(path, []byte("abc"), 0o755); err != nil {
		t.Fatal(err)
	}
	tag, err := ImageTag(path)
	if err != nil {
		t.Fatal(err)
	}
	if tag != "ba7816bf8f01cfea" {
		t.Errorf("ImageTag = %q, want ba7816bf8f01cfea", tag)
	}
}

// The token is made once, and kept across the daemon's restarts: a daemon
// that starts again with the same binary finds its services still running,
// and still answering it.
func TestTokenIsMadeOnceAndKept(t *testing.T) {
	dir, binary := t.TempDir(), filepath.Join(t.TempDir(), "homestead")
	first, err := New(dir, binary, newFakePodman(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	second, err := New(dir, binary, newFakePodman(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(first.Token()) {
		t.Errorf("Token() = %q, want 64 hex digits", first.Token())
	}
	if second.Token() != first.Token() {
		t.Errorf("the second New's token is %q, want the first's, %q", second.Token(), first.Token())
	}
	fi, err := os.Stat(filepath.Join(dir, "services.token"))
	if err != nil {
		t.Fatal(err)
	}
	if mode := fi.Mode().Perm(); mode != 0o600 {
		t.Errorf("services.token has mode %o, want 600", mode)
	}
}

// A token file that other accounts may read is refused: the token is what
// keeps them from the services.
func TestTokenReadableByOthersIsRefused(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "services.token")
	if err := os.WriteFile(path, []byte(strings.Repeat("a", 64)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := New(dir, filepath.Join(dir, "homestead"), newFakePodman(), slog.New(slog.DiscardHandler))
	if err == nil || !strings.Contains(err.Error(), "services.token") {
		t.Errorf("New with a token file of mode 644 = %v, want an error naming services.token", err)
	}
}

func TestEnsureImportsTheImageWhenMissing(t *testing.T) {
	s := newSupervised(t)
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	imports := named(s.podman.take(), "import")
	if len(imports) != 1 {
		t.Fatalf("Ensure made %d imports, want 1", len(imports))
	}
	want := []string{"import", "--change", `ENTRYPOINT ["/homestead"]`, "-", testImage}
	if !slices.Equal(imports[0].args, want) {
		t.Errorf("the import's args = %q, want %q", imports[0].args, want)
	}
	r := tar.NewReader(bytes.NewReader(imports[0].stdin))
	h, err := r.Next()
	if err != nil {
		t.Fatalf("the import's stdin is no tar: %v", err)
	}
	if h.Name != "homestead" || h.Mode != 0o755 || h.Uid != 0 || h.Typeflag != tar.TypeReg {
		t.Errorf("the tar's entry is %q, mode %o, uid %d, type %c; want homestead, 755, 0, a file", h.Name, h.Mode, h.Uid, h.Typeflag)
	}
	content, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != testBinary {
		t.Errorf("the tar's entry holds %q, want the binary's %q", content, testBinary)
	}
	if _, err := r.Next(); err != io.EOF {
		t.Errorf("the tar has more than one entry: %v", err)
	}
}

// The image of the binary's tag is made once: an Ensure that finds it does
// not import it again.
func TestEnsureKeepsTheImageOfThisTag(t *testing.T) {
	s := newSupervised(t)
	s.podman.images[testImage] = true
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if imports := named(s.podman.take(), "import"); len(imports) != 0 {
		t.Errorf("Ensure imported %q, though the image exists", lines(imports))
	}
}

func TestEnsureRunsTheContainerWithItsOptions(t *testing.T) {
	s := newSupervised(t)
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	runs := named(s.podman.take(), "run")
	if len(runs) != 1 {
		t.Fatalf("Ensure made %d runs, want 1", len(runs))
	}
	run := runs[0]
	args := strings.Join(run.args, " ")
	for _, want := range []string{
		"--name homestead-services",
		"--userns=auto",
		"-p 127.0.0.1:7444:7444",
		"-v homestead-services:/data:U",
		"--env HOMESTEAD_SERVICES_TOKEN ",
		"--env HOMESTEAD_CLUSTER_CA ",
		" " + testImage + " services --data-dir /data --listen :7444",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("the run's args %q hold no %q", args, want)
		}
	}
	if !strings.HasSuffix(args, testImage+" services --data-dir /data --listen :7444") {
		t.Errorf("the run's args %q do not end with the image, then the services' command", args)
	}
	for _, want := range []string{"HOMESTEAD_SERVICES_TOKEN=" + s.Token(), "HOMESTEAD_CLUSTER_CA=" + testCA} {
		if !slices.Contains(run.env, want) {
			t.Errorf("the run's environment %q holds no %q", run.env, want)
		}
	}
	for _, a := range run.args {
		if strings.Contains(a, s.Token()) {
			t.Errorf("the run's argument %q holds the token, which every account may read", a)
		}
	}
}

func TestEnsureReplacesAContainerOfAnotherTag(t *testing.T) {
	s := newSupervised(t)
	s.podman.images[testImage] = true
	s.podman.container = &fakeContainer{status: "running", image: "localhost/homestead-services:0123456789abcdef"}
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	var changes []string
	for _, l := range lines(s.podman.take()) {
		if strings.HasPrefix(l, "rm ") || strings.HasPrefix(l, "run ") {
			changes = append(changes, strings.Fields(l)[0])
		}
	}
	if !slices.Equal(changes, []string{"rm", "run"}) {
		t.Errorf("Ensure's changes = %q, want rm, then run", changes)
	}
	if s.podman.container == nil || s.podman.container.image != testImage {
		t.Errorf("the container is %+v, want one of %s", s.podman.container, testImage)
	}
}

// A daemon that starts again with the same binary finds its services
// running, and leaves them so: no Synced folder stalls for a daemon's
// restart.
func TestEnsureLeavesARunningContainerOfThisTag(t *testing.T) {
	s := newSupervised(t)
	s.podman.images[testImage] = true
	s.podman.container = &fakeContainer{status: "running", image: testImage}
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, l := range lines(s.podman.take()) {
		if first := strings.Fields(l)[0]; first == "run" || first == "start" || first == "rm" {
			t.Errorf("Ensure ran podman %s, on a running container of this tag", l)
		}
	}
}

// A container that stopped is started again, at most once a
// workload.StartLimit, as the reconciler starts a container's unit.
func TestEnsureStartsAStoppedContainerAtMostOncePerStartLimit(t *testing.T) {
	s := newSupervised(t)
	s.podman.images[testImage] = true
	s.podman.container = &fakeContainer{status: "exited", image: testImage}
	starts := func() int {
		if err := s.Ensure(t.Context()); err != nil {
			t.Fatal(err)
		}
		return len(named(s.podman.take(), "start"))
	}
	if n := starts(); n != 1 {
		t.Fatalf("Ensure on an exited container started it %d times, want 1", n)
	}
	s.podman.container.status = "exited"
	s.now = s.now.Add(workload.StartLimit - time.Second)
	if n := starts(); n != 0 {
		t.Errorf("Ensure within StartLimit of the last start started it %d times, want 0", n)
	}
	s.now = s.now.Add(time.Second)
	if n := starts(); n != 1 {
		t.Errorf("Ensure StartLimit after the last start started it %d times, want 1", n)
	}
}

func TestRemoveKeepsTheVolume(t *testing.T) {
	s := newSupervised(t)
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.podman.take()
	if err := s.Remove(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	calls := lines(s.podman.take())
	if !slices.Contains(calls, "rm --force --ignore homestead-services") {
		t.Errorf("Remove's calls %q remove no container", calls)
	}
	if s.podman.container != nil || !s.podman.volume {
		t.Errorf("after Remove(true): container %+v, volume %v; want none, and the volume kept", s.podman.container, s.podman.volume)
	}
}

func TestRemoveWithoutKeepingRemovesTheVolume(t *testing.T) {
	s := newSupervised(t)
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if s.podman.container != nil || s.podman.volume {
		t.Errorf("after Remove(false): container %+v, volume %v; want neither", s.podman.container, s.podman.volume)
	}
	if err := s.Remove(t.Context(), false); err != nil {
		t.Errorf("Remove(false) with nothing left to remove = %v, want nil", err)
	}
}

// Where no Podman is installed, no container of the services can be: a
// worker of that machine has nothing to remove.
func TestRemoveWithNoPodmanHasNothingToRemove(t *testing.T) {
	s := newSupervised(t)
	s.run = noPodman{}
	for _, keep := range []bool{true, false} {
		if err := s.Remove(t.Context(), keep); err != nil {
			t.Errorf("Remove(%v) with no Podman = %v, want nil", keep, err)
		}
	}
}

type noPodman struct{}

func (noPodman) Podman(context.Context, []string, io.Reader, ...string) ([]byte, error) {
	return nil, fmt.Errorf("%w: exec: \"podman\": executable file not found in $PATH", errNoPodman)
}

// fakeServices answers Status with tag, or fails with err.
type fakeServices struct {
	tag string
	err error
}

func (f fakeServices) Status(context.Context, *pb.ServicesStatusRequest) (*pb.ServicesStatusResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &pb.ServicesStatusResponse{ImageTag: f.tag}, nil
}

// The Doctor's Services row says why the services don't serve, in a few
// words; a failure holds back no container of the node's.
func TestCheckSaysWhy(t *testing.T) {
	for _, c := range []struct {
		name     string
		services fakeServices
		missing  bool
		ok       bool
		found    string
	}{
		{name: "not answering", services: fakeServices{err: errors.New("connection refused")}, found: "not answering"},
		{name: "another tag", services: fakeServices{tag: "0123456789abcdef"}, found: "old version"},
		{name: "this tag", services: fakeServices{tag: testTag}, ok: true},
		{name: "no binary", services: fakeServices{tag: testTag}, missing: true, found: "homestead-linux missing"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSupervised(t)
			s.client = c.services
			if c.missing {
				if err := os.Remove(s.binary); err != nil {
					t.Fatal(err)
				}
			}
			got := s.Check(t.Context())
			if got.Name != "Services" || got.OK != c.ok || (!c.ok && got.Found != c.found) {
				t.Errorf("Check() = %+v, want Services, OK %v, found %q", got, c.ok, c.found)
			}
			if !c.ok && (got.Fix == "" || !got.Contained) {
				t.Errorf("Check() = %+v, want a fix, and contained: the node runs its containers all the same", got)
			}
		})
	}
}

// The Services row says why the last Ensure failed, as Podman said it,
// until one works.
func TestCheckSaysWhyEnsureFailed(t *testing.T) {
	s := newSupervised(t)
	s.client = fakeServices{tag: testTag}
	s.podman.container = &fakeContainer{status: "exited", image: testImage}
	s.podman.images[testImage] = true
	s.run = failingStart{s.podman}
	if err := s.Ensure(t.Context()); err == nil {
		t.Fatal("Ensure with a start that fails = nil, want its error")
	}
	if got := s.Check(t.Context()); got.OK || got.Found != "Error: the container's start failed" {
		t.Errorf("Check() after a failed Ensure = %+v, want Podman's last line", got)
	}
	s.run = s.podman
	s.now = s.now.Add(workload.StartLimit)
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := s.Check(t.Context()); !got.OK {
		t.Errorf("Check() after an Ensure that worked = %+v, want OK", got)
	}
}

// failingStart is the fake Podman, but for its start of the container,
// which fails.
type failingStart struct{ *fakePodman }

func (f failingStart) Podman(ctx context.Context, env []string, stdin io.Reader, args ...string) ([]byte, error) {
	if len(args) > 0 && args[0] == "start" {
		return []byte("Error: the container's start failed\n"), errExit
	}
	return f.fakePodman.Podman(ctx, env, stdin, args...)
}

// The daemon's client of its services carries the token, which the
// services check.
func TestClientCarriesTheToken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	s := newSupervised(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- services.Run(ctx, services.Config{
			DataDir: t.TempDir(), Listen: addr, Token: s.Token(), ImageTag: testTag,
			DaemonURL: "https://host.containers.internal:7443", ClusterCA: []byte(testCA), Log: slog.New(slog.DiscardHandler),
		})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("services.Run = %v, want nil once its context ended", err)
		}
	})
	client := newClient("http://"+addr, s.Token())
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Status(t.Context(), &pb.ServicesStatusRequest{})
		if err == nil {
			if resp.GetImageTag() != testTag {
				t.Errorf("Status().ImageTag = %q, want %q", resp.GetImageTag(), testTag)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the services did not answer the client within 5 seconds: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
