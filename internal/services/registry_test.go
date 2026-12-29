package services

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/transport"
)

// registryFolder is the registry's Cluster folder, as SetClusterFolders names
// it: in charge on owner at generation, kept on copies, with no callers, as no
// container uses it.
func registryFolder(owner uuid.UUID, generation uint64, copies ...uuid.UUID) *pb.ServicesClusterFolder {
	return &pb.ServicesClusterFolder{
		Container: records.RegistryName, Path: records.RegistryFolder,
		ShareId: records.ClusterShareID(records.RegistryName, records.RegistryFolder).String(),
		Owner:   owner.String(), Generation: generation, Copies: ids(copies),
		Created: timestamppb.New(records.RegistryCreated),
	}
}

// registryClient calls the registry on the port of a node's services, at
// addr, through client.
type registryClient struct {
	t      *testing.T
	addr   string
	client *http.Client
}

// registry is a client of n's registry, as its daemon calls it: with the
// token.
func (n *testNode) registry(t *testing.T) registryClient {
	return registryClient{t: t, addr: n.addr, client: testPortClient()}
}

// call sends method to path, on the port, with body and the headers given as
// pairs of name and value, and returns the response and its body.
func (r registryClient) call(method, path string, body []byte, header ...string) (*http.Response, []byte) {
	r.t.Helper()
	req, err := http.NewRequestWithContext(r.t.Context(), method, r.addr+path, bytes.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := r.client.Do(req)
	if err != nil {
		r.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		r.t.Fatalf("%s %s: reading the answer: %v", method, path, err)
	}
	return resp, b
}

// waitServed waits until the node serves the registry, its copy in charge of
// the folder open.
func (r registryClient) waitServed() {
	r.t.Helper()
	eventually(r.t, "the registry is served", func() bool {
		resp, _ := r.call(http.MethodGet, "/v2/", nil)
		return resp.StatusCode == http.StatusOK
	})
}

// pushBlob pushes b to repo whole, in one call.
func (r registryClient) pushBlob(repo string, b []byte) {
	r.t.Helper()
	resp, body := r.call(http.MethodPost, "/v2/"+repo+"/blobs/uploads/?digest="+digestOf(b), b)
	wantStatus(r.t, resp, body, http.StatusCreated)
}

// startUpload starts an upload to repo, and returns its Location.
func (r registryClient) startUpload(repo string) string {
	r.t.Helper()
	resp, body := r.call(http.MethodPost, "/v2/"+repo+"/blobs/uploads/", nil)
	wantStatus(r.t, resp, body, http.StatusAccepted)
	return resp.Header.Get("Location")
}

// patch adds chunk, from the upload's byte first, to the upload at loc.
func (r registryClient) patch(loc string, first int, chunk []byte) (*http.Response, []byte) {
	r.t.Helper()
	return r.call(http.MethodPatch, loc, chunk, "Content-Type", "application/octet-stream",
		"Content-Range", fmt.Sprintf("%d-%d", first, first+len(chunk)-1))
}

// putManifest puts the OCI manifest m in repo under tag.
func (r registryClient) putManifest(repo, tag string, m []byte) {
	r.t.Helper()
	resp, body := r.call(http.MethodPut, "/v2/"+repo+"/manifests/"+tag, m, "Content-Type", registry.OCIManifest)
	wantStatus(r.t, resp, body, http.StatusCreated)
}

// wantRead checks that GET of path answers want.
func (r registryClient) wantRead(path string, want []byte) {
	r.t.Helper()
	resp, body := r.call(http.MethodGet, path, nil)
	wantStatus(r.t, resp, body, http.StatusOK)
	if !bytes.Equal(body, want) {
		r.t.Errorf("GET %s answered %d bytes, not the %d pushed", path, len(body), len(want))
	}
}

func wantStatus(t *testing.T, resp *http.Response, body []byte, status int) {
	t.Helper()
	if resp.StatusCode != status {
		t.Fatalf("%s %s answered %s, want %d: %s", resp.Request.Method, resp.Request.URL.Path, resp.Status, status, body)
	}
}

// wantError checks that resp answered status with the protocol's error of
// code, and returns its message.
func wantError(t *testing.T, resp *http.Response, body []byte, status int, code string) string {
	t.Helper()
	wantStatus(t, resp, body, status)
	var e struct {
		Errors []struct{ Code, Message string } `json:"errors"`
	}
	if err := json.Unmarshal(body, &e); err != nil || len(e.Errors) != 1 || e.Errors[0].Code != code {
		t.Fatalf("%s %s answered %s, want the error %s", resp.Request.Method, resp.Request.URL.Path, body, code)
	}
	return e.Errors[0].Message
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// manifestOf is the OCI manifest of the image of config and layers, as JSON
// of size bytes, padded with an annotation; as it is when size is 0.
func manifestOf(t *testing.T, size int, config []byte, layers ...[]byte) []byte {
	t.Helper()
	type descriptor struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
		Size      int    `json:"size"`
	}
	m := struct {
		SchemaVersion int               `json:"schemaVersion"`
		MediaType     string            `json:"mediaType"`
		Config        descriptor        `json:"config"`
		Layers        []descriptor      `json:"layers"`
		Annotations   map[string]string `json:"annotations,omitempty"`
	}{
		SchemaVersion: 2, MediaType: registry.OCIManifest,
		Config: descriptor{"application/vnd.oci.image.config.v1+json", digestOf(config), len(config)},
	}
	for _, l := range layers {
		m.Layers = append(m.Layers, descriptor{"application/vnd.oci.image.layer.v1.tar", digestOf(l), len(l)})
	}
	encode := func() []byte {
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if size == 0 {
		return encode()
	}
	m.Annotations = map[string]string{"pad": ""}
	m.Annotations["pad"] = strings.Repeat("x", size-len(encode()))
	return encode()
}

// randomBytes is n random bytes.
func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

// localRegistry is the registry of services that run in the test's own process,
// whose Cluster folders and registry the test reaches: SetClusterFolders has
// made this node the owner of the registry's folder, with no other copy, and
// the registry is served as the port serves it, its calls kept (calls), behind
// the token, over TLS and HTTP/2, once its copy in charge is open.
type localRegistry struct {
	registryClient
	self           uuid.UUID
	clusterFolders *clusterFolders
	reg            *clusterRegistry
	calls          *callsUnderWay
}

// newLocalRegistry runs the registry of services whose Cluster folders keep
// time by clk, and log to log, until the test ends.
func newLocalRegistry(t *testing.T, clk clock.Clock, log *slog.Logger) *localRegistry {
	t.Helper()
	s := newClusterFolders(t.TempDir(), testDaemonAddr, &http.Client{Transport: noDaemon{}}, log)
	s.clock = clk
	t.Cleanup(s.close)
	l := &localRegistry{self: uuid.New(), clusterFolders: s, reg: newClusterRegistry(s, log), calls: &callsUnderWay{reading: map[*readEnd]struct{}{}}}
	srv := httptest.NewUnstartedServer(l.calls.track(requireRegistryToken(testToken, l.reg)))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	client := &http.Client{Transport: withToken{token: testToken, next: srv.Client().Transport}}
	l.registryClient = registryClient{t: t, addr: srv.URL, client: client}
	l.set(registryFolder(l.self, 1, l.self))
	l.waitServed()
	return l
}

// set tells the services the registry's folder, as folder names it,
// and the images pinned.
func (l *localRegistry) set(folder *pb.ServicesClusterFolder, pinned ...*pb.ServicesPinnedImage) {
	l.t.Helper()
	if err := l.clusterFolders.set(&pb.SetClusterFoldersRequest{SelfNode: l.self.String(), Folders: []*pb.ServicesClusterFolder{folder}, PinnedImages: pinned}); err != nil {
		l.t.Fatal(err)
	}
}

// The services whose copy of the registry's folder is in charge serve the
// registry from it: an image pushed through their port, with the token,
// pulls back, and its files are in the copy. A call without the token, to
// any path under /v2/, is refused in the protocol's error, and changes
// nothing, as every call to the port without it.
func TestTheRegistryServesFromTheCopyInCharge(t *testing.T) {
	a := newTestNodes().start(t, uuid.New(), t.TempDir())
	a.setClusterFolders(t, registryFolder(a.id, 1, a.id))
	r := a.registry(t)
	r.waitServed()
	config, layer := []byte(`{"architecture":"arm64","os":"linux"}`), []byte("the bytes of a layer")
	r.pushBlob("team/app", config)
	r.pushBlob("team/app", layer)
	m := manifestOf(t, 0, config, layer)
	r.putManifest("team/app", "1.0", m)

	r.wantRead("/v2/team/app/manifests/1.0", m)
	r.wantRead("/v2/team/app/blobs/"+digestOf(config), config)
	r.wantRead("/v2/team/app/blobs/"+digestOf(layer), layer)
	copied := filepath.Join(nodefiles.ClusterFolder(a.dir, records.RegistryName, records.RegistryFolder), "blobs", "sha256", strings.TrimPrefix(digestOf(layer), "sha256:"))
	if got, err := os.ReadFile(copied); err != nil || !bytes.Equal(got, layer) {
		t.Errorf("the copy holds %q, %v in %s, want the layer", got, err, copied)
	}

	noToken := registryClient{t: t, addr: a.addr, client: transport.ServicesPortClient(&net.Dialer{}, testCert.Certificate[0])}
	loc := r.startUpload("team/app")
	for _, c := range []struct {
		method, path string
		body         []byte
	}{
		{http.MethodGet, "/v2/", nil},
		{http.MethodPatch, loc, layer},
		{http.MethodPut, "/v2/team/app/manifests/2.0", m},
	} {
		resp, body := noToken.call(c.method, c.path, c.body)
		wantError(t, resp, body, http.StatusUnauthorized, ociregistry.CodeUnauthorized)
	}
	resp, body := r.call(http.MethodGet, loc, nil)
	wantStatus(t, resp, body, http.StatusNoContent)
	if got := resp.Header.Get("Range"); got != "0-0" {
		t.Errorf("the upload holds the bytes %s, want none: the PATCH without the token landed", got)
	}
	resp, body = r.call(http.MethodGet, "/v2/team/app/manifests/2.0", nil)
	wantError(t, resp, body, http.StatusNotFound, "MANIFEST_UNKNOWN")
}

// Services whose copy of the registry's folder isn't in charge answer that
// the registry is elsewhere, in the protocol's error.
func TestTheRegistryIsElsewhereWhenTheCopyIsntInCharge(t *testing.T) {
	a := newTestNodes().start(t, uuid.New(), t.TempDir())
	other := uuid.New()
	a.setClusterFolders(t, registryFolder(other, 1, a.id, other))
	resp, body := a.registry(t).call(http.MethodGet, "/v2/_catalog", nil)
	const says = "the registry's copy in charge is on another node"
	if msg := wantError(t, resp, body, http.StatusServiceUnavailable, ociregistry.CodeUnavailable); msg != says {
		t.Errorf("the error says %q, want %q", msg, says)
	}
}

// A layer much larger than a Cluster folder's log keeps in one call, pushed in
// one PATCH, and the largest manifest the registry takes, which it writes in
// one Write, go through the copy in charge in calls the log keeps: they read
// back whole, and the copy never breaks.
func TestABigLayerDoesntBreakTheFolder(t *testing.T) {
	l := newLocalRegistry(t, clock.Real(), slog.New(slog.DiscardHandler))
	open := l.clusterFolders.copyInCharge(registryKey)

	layer := randomBytes(10 << 20)
	loc := l.startUpload("team/app")
	resp, body := l.patch(loc, 0, layer)
	wantStatus(t, resp, body, http.StatusAccepted)
	resp, body = l.call(http.MethodPut, loc+"?digest="+digestOf(layer), nil)
	wantStatus(t, resp, body, http.StatusCreated)
	config := []byte(`{"architecture":"amd64","os":"linux"}`)
	l.pushBlob("team/app", config)
	m := manifestOf(t, 4<<20, config, layer)
	l.putManifest("team/app", "1.0", m)

	l.wantRead("/v2/team/app/blobs/"+digestOf(layer), layer)
	l.wantRead("/v2/team/app/manifests/1.0", m)
	if err := open.Problem(); err != nil {
		t.Errorf("the copy in charge broke: %v", err)
	}
	if l.clusterFolders.copyInCharge(registryKey) != open {
		t.Error("the copy in charge was opened anew")
	}
}

// An upload under way as the registry's copy in charge moves to another node
// fails with the protocol's error, and leaves nothing of the chunk refused;
// once the copy is back in charge, the blob isn't served until an upload of
// it finishes.
func TestAPushFailsCleanlyWhenTheCopyMoves(t *testing.T) {
	a := newTestNodes().start(t, uuid.New(), t.TempDir())
	other := uuid.New()
	a.setClusterFolders(t, registryFolder(a.id, 1, a.id))
	r := a.registry(t)
	r.waitServed()
	layer := []byte("a layer pushed in two chunks")
	loc := r.startUpload("team/app")
	resp, body := r.patch(loc, 0, layer[:10])
	wantStatus(t, resp, body, http.StatusAccepted)

	moved := registryFolder(other, 2, a.id, other)
	moved.Previous = a.id.String()
	a.setClusterFolders(t, moved)
	resp, body = r.patch(loc, 10, layer[10:])
	wantError(t, resp, body, http.StatusServiceUnavailable, ociregistry.CodeUnavailable)

	back := registryFolder(a.id, 3, a.id)
	back.Previous, back.PreviousGone = other.String(), true
	a.setClusterFolders(t, back)
	r.waitServed()
	resp, body = r.call(http.MethodGet, loc, nil)
	wantStatus(t, resp, body, http.StatusNoContent)
	if got := resp.Header.Get("Range"); got != "0-9" {
		t.Errorf("the upload holds the bytes %s, want 0-9: the first chunk alone", got)
	}
	resp, body = r.call(http.MethodGet, "/v2/team/app/blobs/"+digestOf(layer), nil)
	wantError(t, resp, body, http.StatusNotFound, "BLOB_UNKNOWN")
	r.pushBlob("team/app", layer)
	r.wantRead("/v2/team/app/blobs/"+digestOf(layer), layer)
}

// patchAnswer is the answer to a PATCH under way.
type patchAnswer struct {
	resp *http.Response
	body []byte
	err  error
}

// patchUnderWay starts a PATCH of a new upload to team/app, and returns
// once its first MiB is in the copy in charge: the rest of its chunk is
// sent on send, and its answer comes on answered.
func (l *localRegistry) patchUnderWay() (send *io.PipeWriter, answered <-chan patchAnswer) {
	t := l.t
	t.Helper()
	loc := l.startUpload("team/app")
	chunks, send := io.Pipe()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, l.addr+loc, chunks)
	if err != nil {
		t.Fatal(err)
	}
	answers := make(chan patchAnswer, 1)
	go func() {
		resp, err := l.client.Do(req)
		if err != nil {
			answers <- patchAnswer{err: err}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		answers <- patchAnswer{resp, body, err}
	}()
	// The registry writes a chunk to the copy a MiB at a time: once the
	// first MiB is in the copy, the PATCH is under way on it.
	if _, err := send.Write(randomBytes(1 << 20)); err != nil {
		t.Fatal(err)
	}
	uploaded := filepath.Join(nodefiles.ClusterFolder(l.clusterFolders.dir, records.RegistryName, records.RegistryFolder), "uploads", path.Base(loc))
	eventually(t, "the first MiB is in the copy", func() bool {
		info, err := os.Stat(uploaded)
		return err == nil && info.Size() == 1<<20
	})
	return send, answers
}

// wantUnavailable checks that a, a PATCH's answer, is 503 UNAVAILABLE, and
// that lines log no error, nor a body cut short: neither is a failure, the
// client's nor the registry's.
func wantUnavailable(t *testing.T, a patchAnswer, lines []string) {
	t.Helper()
	if a.err != nil {
		t.Fatal(a.err)
	}
	wantError(t, a.resp, a.body, http.StatusServiceUnavailable, ociregistry.CodeUnavailable)
	for _, line := range lines {
		if strings.HasPrefix(line, "ERROR ") || strings.Contains(line, "body was cut short") {
			t.Errorf("logged %q, want neither an error nor a body cut short", line)
		}
	}
}

// A PATCH under way as its copy closes, the charge moving to another node,
// is answered as one after the move is, 503 UNAVAILABLE, which its client
// retries: it is no failure of the registry's, and nothing logs it as one.
func TestAPushUnderWayAsItsCopyClosesIsUnavailable(t *testing.T) {
	lines := &logtest.Lines{}
	l := newLocalRegistry(t, clock.Real(), slog.New(lines))
	open := l.clusterFolders.copyInCharge(registryKey)
	send, answered := l.patchUnderWay()

	other := uuid.New()
	moved := registryFolder(other, 2, l.self, other)
	moved.Previous = l.self.String()
	l.set(moved)
	eventually(t, "the copy the PATCH is under way on closes", func() bool {
		s := open.Session()
		errno := syscall.Errno(s.Call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."}).GetErrno())
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		return errno == syscall.EIO
	})
	if _, err := send.Write([]byte("the rest of the chunk")); err != nil {
		t.Fatal(err)
	}
	if err := send.Close(); err != nil {
		t.Fatal(err)
	}
	wantUnavailable(t, <-answered, lines.Take())
}

// A PATCH under way as the services stop, which end the reading of every
// call (callsUnderWay.endReading), is answered 503 UNAVAILABLE, which its
// client retries at the services in charge then: not as a body its client
// cut short.
func TestAPushUnderWayAsTheServicesStopIsUnavailable(t *testing.T) {
	lines := &logtest.Lines{}
	l := newLocalRegistry(t, clock.Real(), slog.New(lines))
	send, answered := l.patchUnderWay()
	l.calls.endReading()
	a := <-answered
	if err := send.Close(); err != nil {
		t.Fatal(err)
	}
	wantUnavailable(t, a, lines.Take())
}

// sweeping runs the registry's sweep until the test ends, and returns what
// has it sweep once, and returns once it has.
func (l *localRegistry) sweeping(clk clock.Clock) (sweep func()) {
	ticks := make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.reg.sweep(ctx, ticks)
	}()
	l.t.Cleanup(func() {
		cancel()
		<-done
	})
	// The second tick is taken once the first one's sweep has ended.
	return func() {
		ticks <- clk.Now()
		ticks <- clk.Now()
	}
}

// The sweep keeps the images SetClusterFolders last said are pinned, though no
// tag names them, and deletes one no longer pinned. Services that restarted, or
// that another node's took over from, sweep nothing before that call: it is
// what puts their copy in charge.
func TestTheSweepKeepsThePinnedImages(t *testing.T) {
	clk := clock.NewFake(time.Now())
	l := newLocalRegistry(t, clk, slog.New(slog.DiscardHandler))
	sweep := l.sweeping(clk)
	config := []byte(`{"architecture":"arm64","os":"linux"}`)
	l.pushBlob("team/app", config)
	old := manifestOf(t, 0, config)
	l.putManifest("team/app", "latest", old)
	l.putManifest("team/app", "latest", manifestOf(t, 1000, config))
	pinned := &pb.ServicesPinnedImage{Repository: "team/app", Digest: digestOf(old)}

	folder := registryFolder(l.self, 1, l.self)
	l.set(folder, pinned)
	clk.Advance(ociregistry.BlobGrace + time.Minute)
	sweep()
	l.wantRead("/v2/team/app/manifests/"+digestOf(old), old)

	l.set(folder)
	sweep()
	resp, body := l.call(http.MethodGet, "/v2/team/app/manifests/"+digestOf(old), nil)
	wantError(t, resp, body, http.StatusNotFound, "MANIFEST_UNKNOWN")
}

// The services in charge of the registry's folder sweep it as each tick
// comes: a blob nothing names goes once ociregistry.BlobGrace has passed
// since it was written, an unfinished upload once ociregistry.UploadGrace
// has, each by its time in the copy.
func TestTheCopyInChargeSweepsTheRegistry(t *testing.T) {
	clk := clock.NewFake(time.Now())
	l := newLocalRegistry(t, clk, slog.New(slog.DiscardHandler))
	sweep := l.sweeping(clk)
	upload := l.startUpload("team/app")
	blob := []byte("a blob no manifest names")
	l.pushBlob("team/app", blob)

	clk.Advance(ociregistry.BlobGrace + time.Minute)
	sweep()
	resp, body := l.call(http.MethodGet, "/v2/team/app/blobs/"+digestOf(blob), nil)
	wantError(t, resp, body, http.StatusNotFound, "BLOB_UNKNOWN")
	resp, body = l.call(http.MethodGet, upload, nil)
	wantStatus(t, resp, body, http.StatusNoContent)

	clk.Advance(ociregistry.UploadGrace)
	sweep()
	resp, body = l.call(http.MethodGet, upload, nil)
	wantError(t, resp, body, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN")
}

// A file call's error keeps its errno, as an open file's call returns it
// (openFile.call): the registry finds a full disk in a WRITE that failed
// with ENOSPC, and deletes the upload (ociregistry's noSpace).
func TestARegistryFileErrorKeepsItsErrno(t *testing.T) {
	write := &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE}
	err := clusterFiles{}.failed(fileError(write, &pb.FileCallResponse{Errno: uint32(syscall.ENOSPC)}, "uploads/an-upload"))
	if !errors.Is(err, syscall.ENOSPC) {
		t.Errorf("a WRITE that failed with ENOSPC is %v, which isn't ENOSPC", err)
	}
}
