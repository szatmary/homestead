package servicesctl

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/podmancmd"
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

// supervised is a Supervisor of these tests, with its fake Podman, the time
// it takes as now, and what it logged.
type supervised struct {
	*Supervisor
	podman *fakePodman
	now    time.Time
	logs   *bytes.Buffer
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
	var logs bytes.Buffer
	s, err := New(dir, binary, fake, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	sv := &supervised{Supervisor: s, podman: fake, now: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC), logs: &logs}
	s.now = func() time.Time { return sv.now }
	return sv
}

// current returns a container of the services in status, of testImage,
// handed the credentials s holds: the one s runs.
func (s *supervised) current(status string) *fakeContainer {
	return &fakeContainer{status: status, image: testImage, credentials: s.creds.digest(), port: "7444"}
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

// The token and the port's certificate are made once, and kept across the
// daemon's restarts: a daemon that starts again with the same binary finds
// its services still running, and still answering it.
func TestCredentialsAreMadeOnceAndKept(t *testing.T) {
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
	if !bytes.Equal(second.creds.tls, first.creds.tls) || !bytes.Equal(second.creds.certDER, first.creds.certDER) {
		t.Error("the second New's port certificate is not the first's")
	}
	if _, err := services.ParsePortCertificate(first.creds.tls); err != nil {
		t.Errorf("the port's certificate and key: %v", err)
	}
	for _, name := range []string{"services.token", "services.pem"} {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if mode := fi.Mode().Perm(); mode != 0o600 {
			t.Errorf("%s has mode %o, want 600", name, mode)
		}
	}
}

// A token file, or a certificate file, that other accounts may read is
// refused: the token keeps them from the services, and the key keeps them
// from being taken for the services.
func TestCredentialsReadableByOthersAreRefused(t *testing.T) {
	for _, name := range []string{"services.token", "services.pem"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if _, err := New(dir, filepath.Join(dir, "homestead"), newFakePodman(), slog.New(slog.DiscardHandler)); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(dir, name), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := New(dir, filepath.Join(dir, "homestead"), newFakePodman(), slog.New(slog.DiscardHandler))
			if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "chmod 600") {
				t.Errorf("New with %s of mode 644 = %v, want an error naming it, and chmod 600", name, err)
			}
		})
	}
}

// A token file, or a certificate file, that holds something else is
// refused, saying to delete it: the daemon then makes a new one.
func TestCredentialsMalformedAreRefused(t *testing.T) {
	for _, name := range []string{"services.token", "services.pem"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, name), []byte("something else\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := New(dir, filepath.Join(dir, "homestead"), newFakePodman(), slog.New(slog.DiscardHandler))
			if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "delete it") {
				t.Errorf("New with %s malformed = %v, want an error naming it, saying to delete it", name, err)
			}
		})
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

// A change of the port replaces the container, which publishes the new one
// of the machine's, and listens in the container where it did.
func TestEnsureReplacesTheContainerOfAnotherPort(t *testing.T) {
	s := newSupervised(t)
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.podman.take()
	s.SetPort(9444)
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls := s.podman.take()
	if n := len(named(calls, "rm")); n != 1 {
		t.Errorf("Ensure removed %d containers, want 1", n)
	}
	runs := named(calls, "run")
	if len(runs) != 1 {
		t.Fatalf("Ensure made %d runs, want 1", len(runs))
	}
	args := strings.Join(runs[0].args, " ")
	for _, want := range []string{"-p 127.0.0.1:9444:7444", "--label homestead.port=9444", "--listen :7444"} {
		if !strings.Contains(args, want) {
			t.Errorf("the run's args %q hold no %q", args, want)
		}
	}
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(named(s.podman.take(), "run")); n != 0 {
		t.Errorf("Ensure again made %d runs, want none", n)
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
		"--env HOMESTEAD_SERVICES_TLS ",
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
	for _, want := range []string{"HOMESTEAD_SERVICES_TOKEN=" + s.Token(), "HOMESTEAD_SERVICES_TLS=" + string(s.creds.tls), "HOMESTEAD_CLUSTER_CA=" + testCA} {
		if !slices.Contains(run.env, want) {
			t.Errorf("the run's environment %q holds no %q", run.env, want)
		}
	}
	for _, a := range run.args {
		if strings.Contains(a, s.Token()) || strings.Contains(a, "PRIVATE KEY") {
			t.Errorf("the run's argument %q holds the token, or the port's key, which every account may read", a)
		}
	}
	if !strings.Contains(s.logs.String(), "level=INFO msg=\"ran the services container\"") {
		t.Errorf("the log %q says nothing at Info of the run", s.logs)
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
		switch strings.Fields(l)[0] {
		case "stop", "logs", "rm", "run":
			changes = append(changes, strings.Fields(l)[0])
		}
	}
	if want := []string{"stop", "logs", "rm", "run"}; !slices.Equal(changes, want) {
		t.Errorf("Ensure's changes = %q, want %q", changes, want)
	}
	if !strings.Contains(s.logs.String(), `line="the services stopped"`) {
		t.Errorf("the log %q holds nothing of what the services said as they stopped", s.logs)
	}
	if s.podman.container == nil || s.podman.container.image != testImage {
		t.Errorf("the container is %+v, want one of %s", s.podman.container, testImage)
	}
	if !strings.Contains(s.logs.String(), "level=INFO msg=\"replaced the services container\"") {
		t.Errorf("the log %q says nothing at Info of the replacement", s.logs)
	}
}

// A container that podman can't stop, as one it lists as running whose
// monitor died, is replaced all the same: the stop only saves its log.
func TestEnsureReplacesAContainerThatDoesNotStop(t *testing.T) {
	s := newSupervised(t)
	s.podman.images[testImage] = true
	s.podman.container = &fakeContainer{status: "running", image: "localhost/homestead-services:0123456789abcdef"}
	s.podman.answers["stop "] = fakeAnswer{out: "Error: the container has no monitor\n", code: 125}
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.podman.container == nil || s.podman.container.image != testImage {
		t.Errorf("the container is %+v, want one of %s", s.podman.container, testImage)
	}
	if !strings.Contains(s.logs.String(), "level=WARN msg=\"the services container didn't stop") {
		t.Errorf("the log %q says nothing at Warn of the stop that failed", s.logs)
	}
}

// Each build the services ran leaves its image behind as the next replaces
// it: an Ensure that runs the container removes every image of the
// services' but its own.
func TestEnsureRemovesTheOldImages(t *testing.T) {
	const old, older, app = "localhost/homestead-services:0123456789abcdef", "localhost/homestead-services:fedcba9876543210", "registry.example/app1:1.0"
	s := newSupervised(t)
	for _, image := range []string{old, older, app} {
		s.podman.images[image] = true
	}
	s.podman.container = &fakeContainer{status: "running", image: old}
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := map[string]bool{testImage: true, app: true}; !maps.Equal(s.podman.images, want) {
		t.Errorf("after the replacement the images are %v, want %v", slices.Sorted(maps.Keys(s.podman.images)), slices.Sorted(maps.Keys(want)))
	}
	if !strings.Contains(s.logs.String(), "level=INFO msg=\"removed the services' old images\"") {
		t.Errorf("the log %q says nothing at Info of the old images' removal", s.logs)
	}
}

// podman may warn before it lists the images: the list is the lines that
// name the services' images, and one of them must be the image the
// container runs, or podman's answer is not what the supervisor asked for.
func TestEnsureReadsTheImageListPastWarnings(t *testing.T) {
	const old = "localhost/homestead-services:0123456789abcdef"
	const warning = "time=\"2026-12-16T12:00:00Z\" level=warning msg=\"the storage driver is slow\"\n"
	for _, c := range []struct {
		name, list string
		ok         bool
	}{
		{name: "warned", list: warning + old + "\n" + testImage + "\n", ok: true},
		{name: "this image not listed", list: warning + old + "\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSupervised(t)
			s.podman.images[old] = true
			s.podman.answers["image ls "] = fakeAnswer{out: c.list}
			err := s.Ensure(t.Context())
			if (err == nil) != c.ok {
				t.Fatalf("Ensure with podman listing %q = %v, want an error: %v", c.list, err, !c.ok)
			}
			if s.podman.images[old] != !c.ok {
				t.Errorf("the old image kept: %v, want %v", s.podman.images[old], !c.ok)
			}
			if got := s.Check(t.Context()); !c.ok && (got.OK || got.Found != "unexpected podman output") {
				t.Errorf("Check() = %+v, want found \"unexpected podman output\"", got)
			}
		})
	}
}

// A removal of the old images that fails fails the Ensure: the Services row
// says why. The container runs all the same.
func TestEnsureFailsWhenTheOldImagesStay(t *testing.T) {
	const old = "localhost/homestead-services:0123456789abcdef"
	s := newSupervised(t)
	s.podman.images[old] = true
	s.podman.container = &fakeContainer{status: "running", image: old}
	s.podman.answers["image rm "] = fakeAnswer{out: "Error: the image is in use\n", code: 2}
	if err := s.Ensure(t.Context()); err == nil {
		t.Fatal("Ensure whose removal of the old images fails = nil, want its error")
	}
	if got := s.Check(t.Context()); got.OK || got.Found != "Error: the image is in use" {
		t.Errorf("Check() = %+v, want podman's last line", got)
	}
	if s.podman.container == nil || s.podman.container.image != testImage {
		t.Errorf("the container is %+v, want one of %s", s.podman.container, testImage)
	}
}

// A replacement whose run fails, once the old container is removed, says
// why on the Services row; the next Ensure runs the container, and removes
// the old image.
func TestEnsureRunsAgainAfterAReplacementsRunFailed(t *testing.T) {
	const old = "localhost/homestead-services:0123456789abcdef"
	s := newSupervised(t)
	s.client = fakeServices{tag: testTag}
	s.podman.images[old] = true
	s.podman.container = &fakeContainer{status: "running", image: old}
	s.podman.answers["run "] = fakeAnswer{out: "Error: the port is in use\n", code: 126}
	if err := s.Ensure(t.Context()); err == nil {
		t.Fatal("Ensure whose run fails = nil, want its error")
	}
	if got := s.Check(t.Context()); got.OK || got.Found != "Error: the port is in use" {
		t.Errorf("Check() after the run failed = %+v, want podman's last line", got)
	}
	if s.podman.container != nil || !s.podman.images[old] {
		t.Errorf("after the failed run: container %+v, the old image kept %v; want none, and the old image kept", s.podman.container, s.podman.images[old])
	}
	delete(s.podman.answers, "run ")
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.podman.container == nil || s.podman.container.image != testImage || s.podman.images[old] {
		t.Errorf("after the next Ensure: container %+v, the old image kept %v; want one of %s, and the old image gone", s.podman.container, s.podman.images[old], testImage)
	}
	if got := s.Check(t.Context()); !got.OK {
		t.Errorf("Check() after the next Ensure = %+v, want OK", got)
	}
}

// Only a container that podman says is not there is missing: an inspect
// that fails for another reason fails the Ensure, which changes nothing.
func TestEnsureFailsWhenTheContainerCannotBeInspected(t *testing.T) {
	s := newSupervised(t)
	s.podman.answers["container inspect "] = fakeAnswer{out: "Error: the database is locked\n", code: 125}
	if err := s.Ensure(t.Context()); err == nil {
		t.Fatal("Ensure whose inspect fails = nil, want its error")
	}
	if got := s.Check(t.Context()); got.OK || got.Found != "Error: the database is locked" {
		t.Errorf("Check() = %+v, want podman's last line", got)
	}
	if changes := changesOf(s.podman.take()); changes != nil {
		t.Errorf("Ensure whose inspect failed ran podman %q", changes)
	}
}

// An inspect whose answer is not the container's status and image fails
// the Ensure, which changes nothing.
func TestEnsureFailsOnAnInspectItCannotRead(t *testing.T) {
	s := newSupervised(t)
	s.podman.answers["container inspect "] = fakeAnswer{out: "running\n"}
	if err := s.Ensure(t.Context()); err == nil {
		t.Fatal("Ensure on an inspect of one field = nil, want its error")
	}
	if got := s.Check(t.Context()); got.OK || got.Found != "unexpected podman output" {
		t.Errorf("Check() = %+v, want found \"unexpected podman output\"", got)
	}
	if changes := changesOf(s.podman.take()); changes != nil {
		t.Errorf("Ensure on an inspect it could not read ran podman %q", changes)
	}
}

// Only an image that podman says is not there (image exists, status 1) is
// imported: a look that fails for another reason fails the Ensure.
func TestEnsureFailsWhenPodmanCannotSayIfTheImageExists(t *testing.T) {
	s := newSupervised(t)
	s.podman.answers["image exists "] = fakeAnswer{out: "Error: the storage is corrupt\n", code: 125}
	if err := s.Ensure(t.Context()); err == nil {
		t.Fatal("Ensure whose image exists fails = nil, want its error")
	}
	if got := s.Check(t.Context()); got.OK || got.Found != "Error: the storage is corrupt" {
		t.Errorf("Check() = %+v, want podman's last line", got)
	}
	if changes := changesOf(s.podman.take()); changes != nil {
		t.Errorf("Ensure whose image exists failed ran podman %q", changes)
	}
}

// changesOf returns the calls of calls that change what podman holds: an
// import, a run, a start or a removal.
func changesOf(calls []podmanCall) []string {
	var changes []string
	for _, l := range lines(calls) {
		switch f := strings.Fields(l); {
		case f[0] == "import", f[0] == "run", f[0] == "start", f[0] == "rm", len(f) > 1 && f[1] == "rm":
			changes = append(changes, l)
		}
	}
	return changes
}

// A daemon that starts again with the same binary finds its services
// running, and leaves them so: no Cluster folder stalls for a daemon's
// restart.
func TestEnsureLeavesARunningContainerOfThisTag(t *testing.T) {
	s := newSupervised(t)
	s.podman.images[testImage] = true
	s.podman.container = s.current("running")
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	// One podman call, every PassInterval, on a Pi: but for a Mac's look at
	// its machine.
	var calls []string
	for _, l := range lines(s.podman.take()) {
		if !strings.HasPrefix(l, "machine inspect ") {
			calls = append(calls, l)
		}
	}
	if want := []string{"container inspect --format " + inspectFormat + " homestead-services"}; !slices.Equal(calls, want) {
		t.Errorf("Ensure's calls on a running container of this tag = %q, want %q", calls, want)
	}
}

// A container that stopped is started again, at most once a
// workload.StartLimit, as the reconciler starts a container's unit.
func TestEnsureStartsAStoppedContainerAtMostOncePerStartLimit(t *testing.T) {
	s := newSupervised(t)
	s.podman.images[testImage] = true
	s.podman.container = s.current("exited")
	starts := func() int {
		if err := s.Ensure(t.Context()); err != nil {
			t.Fatal(err)
		}
		return len(named(s.podman.take(), "start"))
	}
	if n := starts(); n != 1 {
		t.Fatalf("Ensure on an exited container started it %d times, want 1", n)
	}
	if !strings.Contains(s.logs.String(), "level=INFO msg=\"started the services container\"") {
		t.Errorf("the log %q says nothing at Info of the start", s.logs)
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
	if !slices.Contains(calls, "rm --force --time=120 --ignore homestead-services") {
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

func (noPodman) Run(context.Context, podmancmd.Command) error {
	return fmt.Errorf("%w: exec: \"podman\": executable file not found in $PATH", podmancmd.ErrNotInstalled)
}

// fakeServices answers Status with tag, version and dataBytes, or fails
// with err.
type fakeServices struct {
	tag       string
	version   string
	dataBytes *uint64
	err       error
}

func (f fakeServices) Status(context.Context, *pb.ServicesStatusRequest) (*pb.ServicesStatusResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &pb.ServicesStatusResponse{ImageTag: f.tag, Version: f.version, DataBytes: f.dataBytes}, nil
}

// The Services row of services that answer says, in a few words, their
// build, as the page shows a node's, and how much data they keep.
func TestCheckSaysTheVersionAndDataSize(t *testing.T) {
	for _, c := range []struct {
		name      string
		version   string
		dataBytes *uint64
		found     string
	}{
		{"an untagged build", "v0.0.0-20261201090000-0123456789ab", proto.Uint64(1_234_567_890), "running 0123456, 1.2G data"},
		{"with changes not committed", "v0.0.0-20261201090000-0123456789ab+dirty", proto.Uint64(16_000_000_000), "running 0123456+dirty, 16G data"},
		{"a release", "v0.3.0", proto.Uint64(0), "running v0.3.0, 0B data"},
		{"before the first measure", "v0.3.0", nil, "running v0.3.0, size unknown"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSupervised(t)
			s.client = fakeServices{tag: testTag, version: c.version, dataBytes: c.dataBytes}
			if got := s.Check(t.Context()); !got.OK || got.Found != c.found {
				t.Errorf("Check() = %+v, want OK, found %q", got, c.found)
			}
		})
	}
}

// SetClusterFolders fails: the supervisor never calls it.
func (fakeServices) SetClusterFolders(context.Context, *pb.SetClusterFoldersRequest) (*pb.SetClusterFoldersResponse, error) {
	return nil, errors.New("fakeServices: the supervisor called SetClusterFolders")
}

// The Doctor's Services row says why the services don't serve, in a few
// words; a failure holds back no container of the node's.
func TestCheckSaysWhy(t *testing.T) {
	for _, c := range []struct {
		name       string
		services   fakeServices
		missing    bool
		ok         bool
		found, fix string
	}{
		{name: "not answering", services: fakeServices{err: errors.New("connection refused")}, found: "not answering", fix: "see the daemon's log"},
		{name: "another tag", services: fakeServices{tag: "0123456789abcdef"}, found: "old version", fix: "see the daemon's log"},
		{name: "this tag", services: fakeServices{tag: testTag}, ok: true},
		{name: "no binary", services: fakeServices{tag: testTag}, missing: true, found: "homestead-linux missing", fix: "reinstall Homestead"},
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
			if got.Name != "Services" || got.OK != c.ok || (!c.ok && (got.Found != c.found || got.Fix != c.fix)) {
				t.Errorf("Check() = %+v, want Services, OK %v, found %q, fix %q", got, c.ok, c.found, c.fix)
			}
			if !c.ok && !got.Contained {
				t.Errorf("Check() = %+v, want contained: the node runs its containers all the same", got)
			}
		})
	}
}

// A failure that is not podman's own says, on the Services row, what failed
// in a few words; the daemon's log has the rest (Ensure's error).
func TestCheckSaysTheSupervisorsOwnFailuresInAFewWords(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(*supervised)
		found string
	}{
		{name: "no Podman", setup: func(s *supervised) { s.run = noPodman{} }, found: "Podman not installed"},
		{name: "no cluster CA", setup: func(s *supervised) {
			if err := os.Remove(nodefiles.CACertPath(s.dataDir)); err != nil {
				t.Fatal(err)
			}
		}, found: "cluster CA unreadable"},
		{name: "binary unreadable", setup: func(s *supervised) {
			if err := os.Chmod(s.binary, 0o000); err != nil {
				t.Fatal(err)
			}
		}, found: "homestead-linux unreadable"},
		{name: "podman wrote nothing", setup: func(s *supervised) {
			s.podman.answers["container inspect "] = fakeAnswer{code: 125}
		}, found: "podman exited 125"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.name == "binary unreadable" && os.Geteuid() == 0 {
				t.Skip("root reads any file")
			}
			s := newSupervised(t)
			c.setup(s)
			err := s.Ensure(t.Context())
			if err == nil {
				t.Fatal("Ensure = nil, want its error")
			}
			if got := s.Check(t.Context()); got.OK || got.Found != c.found || got.Fix != "see the daemon's log" {
				t.Errorf("Check() = %+v, want found %q, and the daemon's log, which holds %q", got, c.found, err)
			}
		})
	}
}

// The Services row says why the last Ensure failed, as Podman said it,
// until one works.
func TestCheckSaysWhyEnsureFailed(t *testing.T) {
	s := newSupervised(t)
	s.client = fakeServices{tag: testTag}
	s.podman.container = s.current("exited")
	s.podman.images[testImage] = true
	s.podman.answers["start "] = fakeAnswer{out: "Error: the container's start failed\n", code: 125}
	if err := s.Ensure(t.Context()); err == nil {
		t.Fatal("Ensure with a start that fails = nil, want its error")
	}
	if got := s.Check(t.Context()); got.OK || got.Found != "Error: the container's start failed" {
		t.Errorf("Check() after a failed Ensure = %+v, want Podman's last line", got)
	}
	delete(s.podman.answers, "start ")
	s.now = s.now.Add(workload.StartLimit)
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := s.Check(t.Context()); !got.OK {
		t.Errorf("Check() after an Ensure that worked = %+v, want OK", got)
	}
}

// The daemon's client of its services reaches them, the real ones, run
// with what the daemon hands their container: over TLS, with the port's
// certificate, which the client accepts, and the token, which the services
// check.
func TestTheServicesAnswerTheirDaemon(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	s := newSupervised(t)
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	env := named(s.podman.take(), "run")[0].env
	clusterCA, _, err := ca.Create(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- services.Run(ctx, addr, services.Config{
			DataDir: t.TempDir(), Token: handed(t, env, "HOMESTEAD_SERVICES_TOKEN"), TLS: []byte(handed(t, env, "HOMESTEAD_SERVICES_TLS")),
			ImageTag: testTag, Version: "v0.3.0", DaemonURL: "https://host.containers.internal:7443", ClusterCA: clusterCA, Log: slog.New(slog.DiscardHandler),
		})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("services.Run = %v, want nil once its context ended", err)
		}
	})
	onPortOf(t, s, addr)
	client := pbconnect.NewServicesServiceClient(connect.NewClient(connecthttp.NewTransport(s.HTTP(), s.URL())))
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

// handed returns the value of the variable name in env, the environment
// podman was run with, which must hold it.
func handed(t *testing.T, env []string, name string) string {
	t.Helper()
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, name+"="); ok {
			return v
		}
	}
	t.Fatalf("the environment %q holds no %s", env, name)
	return ""
}

// otherServer is a server that holds the services' port in their place, as
// another account's process may while the container is not running: over
// TLS with a certificate of its own, or over HTTP/2 with no TLS. It records
// the headers of every call it hears, and answers none.
type otherServer struct {
	addr string

	mu    sync.Mutex
	heard []http.Header
}

func newOtherServer(t *testing.T, withTLS bool) *otherServer {
	t.Helper()
	o := &otherServer{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.mu.Lock()
		o.heard = append(o.heard, r.Header.Clone())
		o.mu.Unlock()
		http.Error(w, "not the services", http.StatusNotFound)
	}))
	srv.EnableHTTP2 = true
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // the client's refusals are the test's to judge
	if withTLS {
		srv.StartTLS()
	} else {
		var protocols http.Protocols
		protocols.SetHTTP1(true)
		protocols.SetUnencryptedHTTP2(true)
		srv.Config.Protocols = &protocols
		srv.Start()
	}
	t.Cleanup(srv.Close)
	o.addr = srv.Listener.Addr().String()
	return o
}

// calls returns the headers of the calls the server heard.
func (o *otherServer) calls() []http.Header {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.heard)
}

// onPortOf has s's services be published on the port of addr, a server's on
// 127.0.0.1, so that its client reaches that server.
func onPortOf(t *testing.T, s *supervised, addr string) {
	t.Helper()
	_, text, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.ParseUint(text, 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	s.SetPort(uint32(port))
}

// Another server that holds the services' port, as another account's may
// while the container doesn't run, hears no call of the daemon's: it never
// gets the token.
func TestNoOtherServerOnThePortHearsTheToken(t *testing.T) {
	for _, c := range []struct {
		name    string
		withTLS bool
	}{
		{"with another certificate", true},
		{"with no TLS", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSupervised(t)
			other := newOtherServer(t, c.withTLS)
			onPortOf(t, s, other.addr)
			client := pbconnect.NewServicesServiceClient(connect.NewClient(connecthttp.NewTransport(s.HTTP(), s.URL())))
			if _, err := client.Status(t.Context(), &pb.ServicesStatusRequest{}); err == nil {
				t.Error("Status of another server on the port = nil, want an error")
			}
			if heard := other.calls(); len(heard) != 0 {
				t.Errorf("the other server heard %d calls, the first with the token %q; want none", len(heard), heard[0].Get(services.TokenHeader))
			}
		})
	}
}

// The Services row says when another server holds the services' port: one
// whose certificate isn't the services'.
func TestCheckSaysAnotherServerHoldsThePort(t *testing.T) {
	s := newSupervised(t)
	other := newOtherServer(t, true)
	onPortOf(t, s, other.addr)
	if got := s.Check(t.Context()); got.OK || got.Found != "port "+s.publishedPort()+" taken" || got.Fix != "see the daemon's log" {
		t.Errorf("Check() with another server on the port = %+v, want found the port taken, and the daemon's log", got)
	}
}

// A token file, or a certificate file, made anew, as after a malformed one
// was deleted, gives the container the new one: a daemon that starts with
// it replaces the running container, which was handed the old, and whose
// services would not answer it, or would show a certificate it refuses.
func TestCredentialsMadeAnewReplaceTheContainer(t *testing.T) {
	for _, name := range []string{"services.token", "services.pem"} {
		t.Run(name, func(t *testing.T) {
			s := newSupervised(t)
			if err := s.Ensure(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(s.dataDir, name)); err != nil {
				t.Fatal(err)
			}
			again, err := New(s.dataDir, s.binary, s.podman, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			s.podman.take()
			if err := again.Ensure(t.Context()); err != nil {
				t.Fatal(err)
			}
			calls := s.podman.take()
			if changes := changesOf(calls); len(changes) != 2 || !strings.HasPrefix(changes[0], "rm ") || !strings.HasPrefix(changes[1], "run ") {
				t.Fatalf("Ensure with %s made anew changed %q, want the container removed, then run", name, changes)
			}
			env := named(calls, "run")[0].env
			if handed(t, env, "HOMESTEAD_SERVICES_TOKEN") != again.Token() || handed(t, env, "HOMESTEAD_SERVICES_TLS") != string(again.creds.tls) {
				t.Errorf("the container run again was not handed the token and certificate the daemon holds now")
			}
			s.podman.take()
			if err := again.Ensure(t.Context()); err != nil {
				t.Fatal(err)
			}
			if changes := changesOf(s.podman.take()); changes != nil {
				t.Errorf("the next Ensure changed %q, want nothing: the container has what the daemon holds", changes)
			}
		})
	}
}

// servicesLines are what the services wrote last, as podman logs gives
// them: the daemon's log gets them when the services fail.
const servicesLines = "time=2026-12-16T12:00:00Z level=INFO msg=\"the services listen\"\ntime=2026-12-16T12:00:01Z level=ERROR msg=\"services: something broke\"\n"

// copied returns how many times the daemon's log holds the services' last
// lines, each with what it says of them, why.
func copied(logs, why string) int {
	return strings.Count(logs, "msg=\"the services container "+why+": its last log lines follow\"")
}

// Services that stop leave their last lines in the daemon's log, where the
// Services row points: once each time the container is found stopped after
// it ran, whether it is started again at once or waits for StartLimit.
func TestStoppedServicesLeaveTheirLastLinesInTheDaemonsLog(t *testing.T) {
	s := newSupervised(t)
	s.podman.images[testImage] = true
	s.podman.container = s.current("exited")
	s.podman.answers["logs --tail 20 homestead-services"] = fakeAnswer{out: servicesLines}
	ensure := func(status string) int {
		t.Helper()
		s.podman.container.status = status
		if err := s.Ensure(t.Context()); err != nil {
			t.Fatal(err)
		}
		return copied(s.logs.String(), "stopped")
	}
	if n := ensure("exited"); n != 1 || !strings.Contains(s.logs.String(), "services: something broke") {
		t.Fatalf("the daemon's log after the container was found stopped = %q, want the services' last lines, once", s.logs)
	}
	if n := ensure("exited"); n != 2 {
		t.Errorf("the services' last lines are in the daemon's log %d times after it stopped again once started; want 2", n)
	}
	if n := ensure("exited"); n != 2 {
		t.Errorf("the services' last lines are in the daemon's log %d times after it was found stopped again, waiting for StartLimit; want still 2", n)
	}
	s.now = s.now.Add(workload.StartLimit)
	if n := ensure("exited"); n != 2 { // started again
		t.Errorf("the services' last lines are in the daemon's log %d times as it is started after StartLimit; want still 2", n)
	}
	if n := ensure("exited"); n != 3 {
		t.Errorf("the services' last lines are in the daemon's log %d times after it stopped again once started; want 3", n)
	}
}

// Services that don't answer leave their last lines in the daemon's log,
// where the Services row points: once until they answer again.
func TestSilentServicesLeaveTheirLastLinesInTheDaemonsLog(t *testing.T) {
	s := newSupervised(t)
	s.podman.answers["logs --tail 20 homestead-services"] = fakeAnswer{out: servicesLines}
	s.client = fakeServices{err: errors.New("connection refused")}
	s.Check(t.Context())
	logs := s.logs.String()
	if copied(logs, "doesn't answer") != 1 || !strings.Contains(logs, "services: something broke") || !strings.Contains(logs, "connection refused") {
		t.Fatalf("the daemon's log after the services didn't answer = %q, want why, and their last lines, once", logs)
	}
	s.Check(t.Context())
	if n := copied(s.logs.String(), "doesn't answer"); n != 1 {
		t.Errorf("the services' last lines are in the daemon's log %d times after a second Check; want 1", n)
	}
	s.client = fakeServices{tag: testTag}
	s.Check(t.Context())
	s.client = fakeServices{err: errors.New("connection refused")}
	s.Check(t.Context())
	if n := copied(s.logs.String(), "doesn't answer"); n != 2 {
		t.Errorf("the services' last lines are in the daemon's log %d times after they answered, then didn't; want 2", n)
	}
}

// The services' container keeps its log as a workload's is kept: podman's
// k8s-file, capped at 1 MB, which podman logs reads.
func TestEnsureKeepsTheServicesLogLikeAWorkloads(t *testing.T) {
	s := newSupervised(t)
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	args := strings.Join(named(s.podman.take(), "run")[0].args, " ")
	for _, want := range []string{"--log-driver=k8s-file", "--log-opt=max-size=1mb"} {
		if !strings.Contains(args, want) {
			t.Errorf("the run's args %q hold no %q", args, want)
		}
	}
}

// Podman gives the services time to stop on their own, above their own
// bound, before it kills them, as it stops their container to replace or
// remove it: so they close their copies clean, and the next start needs no
// catch-up. A removal that deletes their data kills them at once.
func TestTheServicesGetTimeToStopCleanly(t *testing.T) {
	s := newSupervised(t)
	s.podman.images[testImage] = true
	s.podman.container = &fakeContainer{status: "running", image: "localhost/homestead-services:0123456789abcdef"}
	if err := s.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	taken := s.podman.take()
	if calls := lines(taken); !slices.Contains(calls, "stop --time=120 homestead-services") {
		t.Errorf("the replacement's calls %q stop the old container without --time=120", calls)
	}
	if run := strings.Join(named(taken, "run")[0].args, " "); !strings.Contains(run, "--stop-timeout=120") {
		t.Errorf("the run's args %q hold no --stop-timeout=120", run)
	}
	for _, c := range []struct {
		keepVolume bool
		rm         string
	}{
		{true, "rm --force --time=120 --ignore homestead-services"},
		{false, "rm --force --time=0 --ignore homestead-services"},
	} {
		if err := s.Ensure(t.Context()); err != nil {
			t.Fatal(err)
		}
		s.podman.take()
		if err := s.Remove(t.Context(), c.keepVolume); err != nil {
			t.Fatal(err)
		}
		if calls := lines(s.podman.take()); !slices.Contains(calls, c.rm) {
			t.Errorf("Remove(%v)'s calls %q hold no %q", c.keepVolume, calls, c.rm)
		}
	}
}

// A podman that hangs as the Doctor's check reads the services' last
// lines holds the check for logTimeout at most: the row then says the
// services don't answer, and the daemon's log why their lines are missing.
func TestCheckIsBoundedWhileTheLogReadHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSupervised(t)
		s.podman.answers["logs "] = fakeAnswer{hangs: true}
		s.client = fakeServices{err: errors.New("connection refused")}
		start := time.Now()
		got := s.Check(t.Context())
		if took := time.Since(start); took > logTimeout {
			t.Errorf("Check took %v with podman logs hanging, want at most %v", took, logTimeout)
		}
		if got.OK || got.Found != "not answering" {
			t.Errorf("Check() = %+v, want found \"not answering\"", got)
		}
		if logs := s.logs.String(); !strings.Contains(logs, "reading its last log lines failed") {
			t.Errorf("the daemon's log = %q, want why the services' last lines are missing", logs)
		}
	})
}
