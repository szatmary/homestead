package ociregistry

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/registry"
)

// testRegistry is a registry served over HTTP, and the test's calls to it.
type testRegistry struct {
	t   *testing.T
	url string
}

// serve serves a registry over files, keeping time by clk.
func serve(t *testing.T, files Files, clk clock.Clock) (testRegistry, *Server) {
	t.Helper()
	s := New(files, clk, slog.New(slog.DiscardHandler))
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return testRegistry{t, srv.URL}, s
}

// newRegistry serves a registry over a new test folder.
func newRegistry(t *testing.T) testRegistry {
	t.Helper()
	r, _ := serve(t, dirFiles(t.TempDir()), clock.Real())
	return r
}

// send sends method to path with body and the headers given as pairs of name
// and value, and returns the response and its body.
func (r testRegistry) send(method, path string, body []byte, header ...string) (*http.Response, []byte, error) {
	req, err := http.NewRequest(method, r.url+path, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp, b, err
}

// call is send, failing the test when the call can't be made.
func (r testRegistry) call(method, path string, body []byte, header ...string) (*http.Response, []byte) {
	r.t.Helper()
	resp, b, err := r.send(method, path, body, header...)
	if err != nil {
		r.t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp, b
}

// pushBlob pushes b to repo whole, and returns its digest.
func (r testRegistry) pushBlob(repo string, b []byte) string {
	r.t.Helper()
	resp, body := r.call("POST", "/v2/"+repo+"/blobs/uploads/?digest="+sha(b), b)
	wantStatus(r.t, resp, body, http.StatusCreated)
	return sha(b)
}

// putManifest puts the manifest m, of mediaType, in repo under ref.
func (r testRegistry) putManifest(repo, ref, mediaType string, m []byte) (*http.Response, []byte) {
	r.t.Helper()
	return r.call("PUT", "/v2/"+repo+"/manifests/"+ref, m, "Content-Type", mediaType)
}

// pushImage pushes the image of config and layers to repo under tag, and
// returns its manifest.
func (r testRegistry) pushImage(repo, tag string, config []byte, layers ...[]byte) []byte {
	r.t.Helper()
	for _, b := range append([][]byte{config}, layers...) {
		r.pushBlob(repo, b)
	}
	m := manifestOf(config, layers...)
	resp, body := r.putManifest(repo, tag, registry.OCIManifest, m)
	wantStatus(r.t, resp, body, http.StatusCreated)
	return m
}

// startUpload starts an upload to repo and returns its Location.
func (r testRegistry) startUpload(repo string) string {
	r.t.Helper()
	resp, body := r.call("POST", "/v2/"+repo+"/blobs/uploads/", nil)
	wantStatus(r.t, resp, body, http.StatusAccepted)
	return resp.Header.Get("Location")
}

// wantJSON checks that GET path answers 200 with the JSON want.
func (r testRegistry) wantJSON(path, want string) {
	r.t.Helper()
	resp, body := r.call("GET", path, nil)
	wantStatus(r.t, resp, body, http.StatusOK)
	if got := strings.TrimSpace(string(body)); got != want {
		r.t.Errorf("GET %s answered %s, want %s", path, got, want)
	}
}

// wantBlob checks that repo serves b.
func (r testRegistry) wantBlob(repo string, b []byte) {
	r.t.Helper()
	resp, body := r.call("GET", "/v2/"+repo+"/blobs/"+sha(b), nil)
	wantStatus(r.t, resp, body, http.StatusOK)
	if !bytes.Equal(body, b) {
		r.t.Errorf("the blob %s reads back as %d bytes, want its %d", sha(b), len(body), len(b))
	}
}

// wantStatus checks that resp answered status.
func wantStatus(t *testing.T, resp *http.Response, body []byte, status int) {
	t.Helper()
	if resp.StatusCode != status {
		t.Fatalf("%s %s answered %s, want %d: %s", resp.Request.Method, resp.Request.URL.Path, resp.Status, status, body)
	}
}

// wantError checks that resp answered status with the protocol's error code,
// in the protocol's JSON.
func wantError(t *testing.T, resp *http.Response, body []byte, status int, code string) {
	t.Helper()
	wantStatus(t, resp, body, status)
	if got := resp.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("%s %s answered the Content-Type %q, want application/json", resp.Request.Method, resp.Request.URL.Path, got)
	}
	var e struct {
		Errors []struct{ Code, Message string }
	}
	if err := json.Unmarshal(body, &e); err != nil || len(e.Errors) != 1 || e.Errors[0].Code != code || e.Errors[0].Message == "" {
		t.Errorf("%s %s answered %s, want one error %s with a message", resp.Request.Method, resp.Request.URL.Path, body, code)
	}
}

// sha is the digest of b.
func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// descriptor names b, of mediaType, as a manifest names its blobs.
func descriptor(mediaType string, b []byte) map[string]any {
	return map[string]any{"mediaType": mediaType, "digest": sha(b), "size": len(b)}
}

// manifestOf is an OCI image manifest naming config and layers.
func manifestOf(config []byte, layers ...[]byte) []byte {
	named := []map[string]any{}
	for _, l := range layers {
		named = append(named, descriptor("application/vnd.oci.image.layer.v1.tar+gzip", l))
	}
	return mustJSON(map[string]any{
		"schemaVersion": 2,
		"mediaType":     registry.OCIManifest,
		"config":        descriptor("application/vnd.oci.image.config.v1+json", config),
		"layers":        named,
	})
}

// indexOf is an OCI index naming the image manifests children, each for
// linux/amd64.
func indexOf(children ...[]byte) []byte {
	named := []map[string]any{}
	for _, c := range children {
		d := descriptor(registry.OCIManifest, c)
		d["platform"] = map[string]any{"os": "linux", "architecture": "amd64"}
		named = append(named, d)
	}
	return mustJSON(map[string]any{"schemaVersion": 2, "mediaType": registry.OCIIndex, "manifests": named})
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func TestPushAndPullAnImage(t *testing.T) {
	r := newRegistry(t)
	config := []byte(`{"architecture":"amd64","os":"linux"}`)
	layer := bytes.Repeat([]byte("a layer's bytes "), 1000)

	resp, body := r.call("GET", "/v2/", nil)
	wantStatus(t, resp, body, http.StatusOK)
	if got := resp.Header.Get("Docker-Distribution-API-Version"); got != "registry/2.0" {
		t.Errorf("GET /v2/ answered Docker-Distribution-API-Version %q, want registry/2.0", got)
	}

	// The configuration, whole in the POST.
	resp, body = r.call("POST", "/v2/team/app/blobs/uploads/?digest="+sha(config), config)
	wantStatus(t, resp, body, http.StatusCreated)
	if got, want := resp.Header.Get("Location"), "/v2/team/app/blobs/"+sha(config); got != want {
		t.Errorf("the configuration's Location is %q, want %q", got, want)
	}
	if got := resp.Header.Get("Docker-Content-Digest"); got != sha(config) {
		t.Errorf("the configuration's Docker-Content-Digest is %q, want %q", got, sha(config))
	}

	// The layer, in two chunks.
	location := r.startUpload("team/app")
	if !strings.HasPrefix(location, "/v2/team/app/blobs/uploads/") {
		t.Fatalf("the upload's Location is %q, want a path under /v2/team/app/blobs/uploads/", location)
	}
	half := len(layer) / 2
	for _, chunk := range [][2]int{{0, half}, {half, len(layer)}} {
		resp, body = r.call("PATCH", location, layer[chunk[0]:chunk[1]],
			"Content-Type", "application/octet-stream", "Content-Range", fmt.Sprintf("%d-%d", chunk[0], chunk[1]-1))
		wantStatus(t, resp, body, http.StatusAccepted)
		if got, want := resp.Header.Get("Range"), fmt.Sprintf("0-%d", chunk[1]-1); got != want {
			t.Errorf("after the chunk up to %d the upload's Range is %q, want %q", chunk[1], got, want)
		}
		location = resp.Header.Get("Location")
	}
	resp, body = r.call("PUT", location+"?digest="+sha(layer), nil)
	wantStatus(t, resp, body, http.StatusCreated)

	manifest := manifestOf(config, layer)
	resp, body = r.putManifest("team/app", "1.0", registry.OCIManifest, manifest)
	wantStatus(t, resp, body, http.StatusCreated)
	if got := resp.Header.Get("Docker-Content-Digest"); got != sha(manifest) {
		t.Errorf("the manifest's Docker-Content-Digest is %q, want %q", got, sha(manifest))
	}

	for _, ref := range []string{"1.0", sha(manifest)} {
		for _, method := range []string{"GET", "HEAD"} {
			resp, body = r.call(method, "/v2/team/app/manifests/"+ref, nil, "Accept", registry.OCIManifest)
			wantStatus(t, resp, body, http.StatusOK)
			if got := resp.Header.Get("Content-Type"); got != registry.OCIManifest {
				t.Errorf("%s of the manifest by %s gave the Content-Type %q, want %q", method, ref, got, registry.OCIManifest)
			}
			if got := resp.Header.Get("Docker-Content-Digest"); got != sha(manifest) {
				t.Errorf("%s of the manifest by %s gave the Docker-Content-Digest %q, want %q", method, ref, got, sha(manifest))
			}
			if resp.ContentLength != int64(len(manifest)) {
				t.Errorf("%s of the manifest by %s gave the Content-Length %d, want %d", method, ref, resp.ContentLength, len(manifest))
			}
			if method == "GET" && !bytes.Equal(body, manifest) {
				t.Errorf("GET of the manifest by %s gave %s, want %s", ref, body, manifest)
			}
		}
	}
	r.wantBlob("team/app", config)
	r.wantBlob("team/app", layer)
	r.wantJSON("/v2/team/app/tags/list", `{"name":"team/app","tags":["1.0"]}`)
	r.wantJSON("/v2/_catalog", `{"repositories":["team/app"]}`)
}

func TestAnUploadFinishesWithItsLastChunk(t *testing.T) {
	r := newRegistry(t)
	layer := []byte("the first half, then the second")
	location := r.startUpload("team/app")
	resp, body := r.call("PATCH", location, layer[:15])
	wantStatus(t, resp, body, http.StatusAccepted)
	resp, body = r.call("PUT", resp.Header.Get("Location")+"?digest="+sha(layer), layer[15:])
	wantStatus(t, resp, body, http.StatusCreated)
	r.wantBlob("team/app", layer)
}

func TestAnUploadSaysWhereItIs(t *testing.T) {
	r := newRegistry(t)
	location := r.startUpload("team/app")
	resp, body := r.call("PATCH", location, []byte("12345"))
	wantStatus(t, resp, body, http.StatusAccepted)

	resp, body = r.call("GET", location, nil)
	wantStatus(t, resp, body, http.StatusNoContent)
	if got := resp.Header.Get("Range"); got != "0-4" {
		t.Errorf("the upload's Range is %q, want 0-4", got)
	}
	if got := resp.Header.Get("Location"); got != location {
		t.Errorf("the upload's Location is %q, want %q", got, location)
	}

	// A chunk that doesn't start where the upload ends is refused, and adds nothing.
	resp, body = r.call("PATCH", location, []byte("67890"), "Content-Range", "6-10")
	wantError(t, resp, body, http.StatusRequestedRangeNotSatisfiable, "BLOB_UPLOAD_INVALID")
	resp, body = r.call("GET", location, nil)
	wantStatus(t, resp, body, http.StatusNoContent)

	// So is a chunk whose Content-Length isn't its range's.
	resp, body = r.call("PATCH", location, []byte("67890"), "Content-Range", "5-14")
	wantError(t, resp, body, http.StatusBadRequest, "BLOB_UPLOAD_INVALID")
	resp, body = r.call("GET", location, nil)
	wantStatus(t, resp, body, http.StatusNoContent)
	if got := resp.Header.Get("Range"); got != "0-4" {
		t.Errorf("after the refused chunks the upload's Range is %q, want 0-4", got)
	}

	resp, body = r.call("DELETE", location, nil)
	wantStatus(t, resp, body, http.StatusNoContent)
	resp, body = r.call("GET", location, nil)
	wantError(t, resp, body, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN")
}

func TestAnIndexNamesManifestsThatMustExist(t *testing.T) {
	r := newRegistry(t)
	config, layer := []byte(`{"os":"linux"}`), []byte("a layer")
	r.pushBlob("team/app", config)
	r.pushBlob("team/app", layer)
	child := manifestOf(config, layer)
	index := indexOf(child)

	resp, body := r.putManifest("team/app", "1.0", registry.OCIIndex, index)
	wantError(t, resp, body, http.StatusBadRequest, "MANIFEST_BLOB_UNKNOWN")

	resp, body = r.putManifest("team/app", sha(child), registry.OCIManifest, child)
	wantStatus(t, resp, body, http.StatusCreated)
	resp, body = r.putManifest("team/app", "1.0", registry.OCIIndex, index)
	wantStatus(t, resp, body, http.StatusCreated)

	resp, body = r.call("GET", "/v2/team/app/manifests/1.0", nil)
	wantStatus(t, resp, body, http.StatusOK)
	if got := resp.Header.Get("Content-Type"); got != registry.OCIIndex {
		t.Errorf("the index's Content-Type is %q, want %q", got, registry.OCIIndex)
	}
}

func TestAWrongDigestIsRefused(t *testing.T) {
	r := newRegistry(t)
	data, other := []byte("the blob's bytes"), sha([]byte("other bytes"))

	location := r.startUpload("team/app")
	resp, body := r.call("PATCH", location, data)
	wantStatus(t, resp, body, http.StatusAccepted)
	resp, body = r.call("PUT", resp.Header.Get("Location")+"?digest="+other, nil)
	wantError(t, resp, body, http.StatusBadRequest, "DIGEST_INVALID")

	// Whole in the POST, too.
	resp, body = r.call("POST", "/v2/team/app/blobs/uploads/?digest="+other, data)
	wantError(t, resp, body, http.StatusBadRequest, "DIGEST_INVALID")

	for _, d := range []string{other, sha(data)} {
		resp, body = r.call("GET", "/v2/team/app/blobs/"+d, nil)
		wantError(t, resp, body, http.StatusNotFound, "BLOB_UNKNOWN")
	}
}

func TestAManifestNamingAMissingBlobIsRefused(t *testing.T) {
	r := newRegistry(t)
	config := []byte(`{"os":"linux"}`)
	r.pushBlob("team/app", config)

	resp, body := r.putManifest("team/app", "1.0", registry.OCIManifest, manifestOf(config, []byte("a layer never pushed")))
	wantError(t, resp, body, http.StatusBadRequest, "MANIFEST_BLOB_UNKNOWN")
	resp, body = r.call("GET", "/v2/team/app/manifests/1.0", nil)
	wantError(t, resp, body, http.StatusNotFound, "MANIFEST_UNKNOWN")
}

func TestAMountFromAnotherRepository(t *testing.T) {
	r := newRegistry(t)
	blob := []byte("a layer two repositories share")
	d := r.pushBlob("team/app", blob)

	resp, body := r.call("POST", "/v2/other/app/blobs/uploads/?mount="+d+"&from=team/app", nil)
	wantStatus(t, resp, body, http.StatusCreated)
	if got, want := resp.Header.Get("Location"), "/v2/other/app/blobs/"+d; got != want {
		t.Errorf("the mount's Location is %q, want %q", got, want)
	}
	if got := resp.Header.Get("Docker-Content-Digest"); got != d {
		t.Errorf("the mount's Docker-Content-Digest is %q, want %q", got, d)
	}
	r.wantBlob("other/app", blob)

	// A blob that isn't there starts an upload instead.
	resp, body = r.call("POST", "/v2/other/app/blobs/uploads/?mount="+sha([]byte("absent"))+"&from=team/app", nil)
	wantStatus(t, resp, body, http.StatusAccepted)
	if got := resp.Header.Get("Location"); !strings.HasPrefix(got, "/v2/other/app/blobs/uploads/") {
		t.Errorf("the mount of an absent blob has the Location %q, want an upload's", got)
	}
}

// Two images on one base push its layers at once (Review Focus 2).
func TestTheSameLayerPushedTwiceAtOnce(t *testing.T) {
	r := newRegistry(t)
	layer := make([]byte, 1<<20)
	rand.Read(layer)

	var locations []string
	for range 2 {
		resp, body := r.call("PATCH", r.startUpload("team/app"), layer)
		wantStatus(t, resp, body, http.StatusAccepted)
		locations = append(locations, resp.Header.Get("Location"))
	}
	start := make(chan struct{})
	statuses := make([]string, len(locations))
	var finishing sync.WaitGroup
	for i, location := range locations {
		finishing.Go(func() {
			<-start
			resp, body, err := r.send("PUT", location+"?digest="+sha(layer), nil)
			switch {
			case err != nil:
				statuses[i] = err.Error()
			case resp.StatusCode != http.StatusCreated:
				statuses[i] = resp.Status + ": " + string(body)
			}
		})
	}
	close(start)
	finishing.Wait()
	for i, s := range statuses {
		if s != "" {
			t.Errorf("finishing upload %d answered %s, want 201", i, s)
		}
	}
	r.wantBlob("team/app", layer)
}

func TestBadNamesAreRefused(t *testing.T) {
	r := newRegistry(t)
	for _, name := range []string{"Team/App", "a//b", "../x"} {
		resp, body := r.call("GET", "/v2/"+name+"/tags/list", nil)
		wantError(t, resp, body, http.StatusBadRequest, "NAME_INVALID")
	}

	// The OCI distribution spec has no code for a bad tag: MANIFEST_INVALID is
	// the nearest.
	config := []byte(`{"os":"linux"}`)
	r.pushBlob("team/app", config)
	manifest := manifestOf(config)
	resp, body := r.putManifest("team/app", strings.Repeat("a", 128), registry.OCIManifest, manifest)
	wantStatus(t, resp, body, http.StatusCreated)
	resp, body = r.putManifest("team/app", strings.Repeat("a", 129), registry.OCIManifest, manifest)
	wantError(t, resp, body, http.StatusBadRequest, "MANIFEST_INVALID")
	// A tag may look like a temporary file's name: those hold a character no
	// tag can.
	resp, body = r.putManifest("team/app", "1.0.tmp-x", registry.OCIManifest, manifest)
	wantStatus(t, resp, body, http.StatusCreated)
	r.wantJSON("/v2/team/app/tags/list", `{"name":"team/app","tags":["1.0.tmp-x","`+strings.Repeat("a", 128)+`"]}`)

	for _, p := range []string{
		"/v2/team/app/blobs/sha256:abc",
		"/v2/team/app/blobs/sha512:" + strings.Repeat("a", 128),
		"/v2/team/app/manifests/sha256:" + strings.Repeat("A", 64),
	} {
		resp, body := r.call("GET", p, nil)
		wantError(t, resp, body, http.StatusBadRequest, "DIGEST_INVALID")
	}
	resp, body = r.call("PUT", r.startUpload("team/app")+"?digest=sha256:abc", nil)
	wantError(t, resp, body, http.StatusBadRequest, "DIGEST_INVALID")
}

func TestBlobHead(t *testing.T) {
	r := newRegistry(t)
	d := r.pushBlob("team/app", []byte("0123456789"))
	resp, body := r.call("HEAD", "/v2/team/app/blobs/"+d, nil)
	wantStatus(t, resp, body, http.StatusOK)
	if resp.ContentLength != 10 || len(body) != 0 {
		t.Errorf("HEAD of the blob gave the Content-Length %d and %d bytes, want 10 and none", resp.ContentLength, len(body))
	}
	if got := resp.Header.Get("Docker-Content-Digest"); got != d {
		t.Errorf("HEAD of the blob gave the Docker-Content-Digest %q, want %q", got, d)
	}
	resp, body = r.call("HEAD", "/v2/team/app/blobs/"+sha([]byte("absent")), nil)
	wantStatus(t, resp, body, http.StatusNotFound)
}

// failingBlobs is a Files whose blobs open, then fail to read.
type failingBlobs struct{ Files }

func (f failingBlobs) Open(name string) (ReadFile, error) {
	file, err := f.Files.Open(name)
	if err != nil || !strings.HasPrefix(name, blobsDir+"/") {
		return file, err
	}
	return failingFile{file}, nil
}

type failingFile struct{ ReadFile }

func (failingFile) ReadAt([]byte, int64) (int, error) { return 0, errors.New("the disk is gone") }

// A blob that fails as it is served has its answer cut short, which the
// client sees, and its failure logged, which nobody else would.
func TestABlobsReadFailureIsLogged(t *testing.T) {
	lines := &logtest.Lines{}
	srv := httptest.NewServer(New(failingBlobs{dirFiles(t.TempDir())}, clock.Real(), slog.New(lines)))
	t.Cleanup(srv.Close)
	r := testRegistry{t, srv.URL}
	d := r.pushBlob("team/app", []byte("0123456789"))

	if _, _, err := r.send("GET", "/v2/team/app/blobs/"+d, nil); err == nil {
		t.Errorf("GET of the blob read whole, want it cut short")
	}
	logged := lines.Take()
	if len(logged) != 1 || !strings.HasPrefix(logged[0], "ERROR reading a blob failed as it was served blob="+d+" err=the disk is gone") {
		t.Errorf("logged %q, want the blob's read failure", logged)
	}
}

// goneFiles is a Files that can't be reached any more, as one another
// server serves now: every Stat fails with ErrUnavailable, and so does every
// read of a file that opens.
type goneFiles struct{ Files }

var errGone = fmt.Errorf("%w: another server serves it", ErrUnavailable)

func (goneFiles) Stat(string) (fs.FileInfo, error) { return nil, errGone }

func (f goneFiles) Open(name string) (ReadFile, error) {
	file, err := f.Files.Open(name)
	if err != nil {
		return nil, err
	}
	return goneFile{file}, nil
}

type goneFile struct{ ReadFile }

func (goneFile) ReadAt([]byte, int64) (int, error) { return 0, errGone }

// unavailableMessage is the message of every 503 the registry answers: it
// says nothing of the node.
const unavailableMessage = "the registry can't be reached here now: try again"

// A folder that can't be reached any more is no failure of the registry's:
// a call is answered 503 UNAVAILABLE, which the client retries, saying
// nothing of why, which is logged; and a blob whose answer it cuts short is
// logged as that. Each is logged at INFO, neither as a failure.
func TestAFolderNoLongerReachedIsUnavailable(t *testing.T) {
	dir := dirFiles(t.TempDir())
	r, _ := serve(t, dir, clock.Real())
	d := r.pushBlob("team/app", []byte("0123456789"))
	lines := &logtest.Lines{}
	gone, _ := loggedRegistry(t, goneFiles{dir}, lines)

	resp, body := gone.call("GET", "/v2/team/app/tags/list", nil)
	wantError(t, resp, body, http.StatusServiceUnavailable, CodeUnavailable)
	if got := errorMessage(t, body); got != unavailableMessage {
		t.Errorf("the 503 says %q, want only %q", got, unavailableMessage)
	}
	if _, _, err := gone.send("GET", "/v2/team/app/blobs/"+d, nil); err == nil {
		t.Errorf("GET of the blob read whole, want it cut short")
	}
	logged := lines.Take()
	if len(logged) != 2 ||
		!strings.HasPrefix(logged[0], "INFO a registry call was answered unavailable") || !strings.Contains(logged[0], "another server serves it") ||
		!strings.HasPrefix(logged[1], "INFO a blob's answer was cut short") {
		t.Errorf("logged %q, want the 503 and why, then the blob's answer cut short, each at INFO", logged)
	}
}

func TestAManifestIsChecked(t *testing.T) {
	r := newRegistry(t)
	config := []byte(`{"os":"linux"}`)
	r.pushBlob("team/app", config)
	manifest := manifestOf(config)
	sha512 := mustJSON(map[string]any{
		"schemaVersion": 2,
		"mediaType":     registry.OCIManifest,
		"config":        map[string]any{"digest": "sha512:" + strings.Repeat("a", 128)},
		"layers":        []any{},
	})
	for _, c := range []struct {
		ref, mediaType string
		body           []byte
		status         int
		code           string
	}{
		{"1.0", registry.OCIManifest, bytes.Repeat([]byte(" "), maxManifest+1), http.StatusRequestEntityTooLarge, "SIZE_INVALID"},
		{"1.0", "application/vnd.example.unknown+json", manifest, http.StatusBadRequest, "MANIFEST_INVALID"},
		{sha([]byte("another manifest")), registry.OCIManifest, manifest, http.StatusBadRequest, "DIGEST_INVALID"},
		{"1.0", registry.OCIManifest, sha512, http.StatusBadRequest, "MANIFEST_INVALID"},
	} {
		resp, body := r.putManifest("team/app", c.ref, c.mediaType, c.body)
		wantError(t, resp, body, c.status, c.code)
	}
	resp, body := r.call("GET", "/v2/team/app/manifests/1.0", nil)
	wantError(t, resp, body, http.StatusNotFound, "MANIFEST_UNKNOWN")
}

func TestDockerMediaTypes(t *testing.T) {
	r := newRegistry(t)
	config, layer := []byte(`{"os":"linux"}`), []byte("a layer")
	r.pushBlob("team/app", config)
	r.pushBlob("team/app", layer)
	child := mustJSON(map[string]any{
		"schemaVersion": 2,
		"mediaType":     registry.DockerManifest,
		"config":        descriptor("application/vnd.docker.container.image.v1+json", config),
		"layers":        []any{descriptor("application/vnd.docker.image.rootfs.diff.tar.gzip", layer)},
	})
	childDescriptor := descriptor(registry.DockerManifest, child)
	childDescriptor["platform"] = map[string]any{"os": "linux", "architecture": "arm64"}
	list := mustJSON(map[string]any{
		"schemaVersion": 2,
		"mediaType":     registry.DockerManifestList,
		"manifests":     []any{childDescriptor},
	})
	resp, body := r.putManifest("team/app", sha(child), registry.DockerManifest, child)
	wantStatus(t, resp, body, http.StatusCreated)
	resp, body = r.putManifest("team/app", "1.0", registry.DockerManifestList, list)
	wantStatus(t, resp, body, http.StatusCreated)

	for ref, mediaType := range map[string]string{"1.0": registry.DockerManifestList, sha(child): registry.DockerManifest} {
		resp, body = r.call("GET", "/v2/team/app/manifests/"+ref, nil)
		wantStatus(t, resp, body, http.StatusOK)
		if got := resp.Header.Get("Content-Type"); got != mediaType {
			t.Errorf("the manifest %s has the Content-Type %q, want %q", ref, got, mediaType)
		}
	}
}

func TestBlobRangeReads(t *testing.T) {
	r := newRegistry(t)
	d := r.pushBlob("team/app", []byte("0123456789"))
	resp, body := r.call("GET", "/v2/team/app/blobs/"+d, nil, "Range", "bytes=2-5")
	wantStatus(t, resp, body, http.StatusPartialContent)
	if string(body) != "2345" {
		t.Errorf("bytes 2-5 read as %q, want 2345", body)
	}
}

func TestDeletingATagLeavesTheManifestByDigest(t *testing.T) {
	r := newRegistry(t)
	manifest := r.pushImage("team/app", "1.0", []byte(`{"os":"linux"}`), []byte("a layer"))

	resp, body := r.call("DELETE", "/v2/team/app/manifests/1.0", nil)
	wantStatus(t, resp, body, http.StatusAccepted)
	r.wantJSON("/v2/team/app/tags/list", `{"name":"team/app","tags":[]}`)
	resp, body = r.call("GET", "/v2/team/app/manifests/1.0", nil)
	wantError(t, resp, body, http.StatusNotFound, "MANIFEST_UNKNOWN")
	resp, body = r.call("GET", "/v2/team/app/manifests/"+sha(manifest), nil)
	wantStatus(t, resp, body, http.StatusOK)
	if !bytes.Equal(body, manifest) {
		t.Errorf("the manifest by digest is %s, want %s", body, manifest)
	}
}

func TestDeletingByDigestDeletesItsTags(t *testing.T) {
	r := newRegistry(t)
	manifest := r.pushImage("team/app", "1.0", []byte(`{"os":"linux"}`))
	resp, body := r.putManifest("team/app", "latest", registry.OCIManifest, manifest)
	wantStatus(t, resp, body, http.StatusCreated)
	r.pushImage("team/app", "2.0", []byte(`{"os":"linux","version":2}`))

	resp, body = r.call("DELETE", "/v2/team/app/manifests/"+sha(manifest), nil)
	wantStatus(t, resp, body, http.StatusAccepted)
	r.wantJSON("/v2/team/app/tags/list", `{"name":"team/app","tags":["2.0"]}`)
	resp, body = r.call("GET", "/v2/team/app/manifests/"+sha(manifest), nil)
	wantError(t, resp, body, http.StatusNotFound, "MANIFEST_UNKNOWN")
}

func TestUnknownThingsAreTheProtocolsErrors(t *testing.T) {
	r := newRegistry(t)
	absent := sha([]byte("absent"))
	for _, c := range []struct {
		method, path string
		status       int
		code         string
	}{
		{"GET", "/v2/team/app/blobs/" + absent, http.StatusNotFound, "BLOB_UNKNOWN"},
		{"GET", "/v2/team/app/manifests/1.0", http.StatusNotFound, "MANIFEST_UNKNOWN"},
		{"GET", "/v2/team/app/manifests/" + absent, http.StatusNotFound, "MANIFEST_UNKNOWN"},
		{"DELETE", "/v2/team/app/manifests/1.0", http.StatusNotFound, "MANIFEST_UNKNOWN"},
		{"PATCH", "/v2/team/app/blobs/uploads/6f1c2b0e-3d4a-4e5f-8a9b-0c1d2e3f4a5b", http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN"},
		{"GET", "/v2/team/app/blobs/uploads/not-an-upload", http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN"},
		{"GET", "/v2/team/app/tags/list", http.StatusNotFound, "NAME_UNKNOWN"},
		{"GET", "/v2/team/app/referrers/" + absent, http.StatusNotFound, "UNSUPPORTED"},
		{"POST", "/v2/team/app/manifests/1.0", http.StatusMethodNotAllowed, "UNSUPPORTED"},
	} {
		resp, body := r.call(c.method, c.path, nil)
		wantError(t, resp, body, c.status, c.code)
	}
}

// syncCounting is a Files that keeps, for each file opened to append to,
// its size at each of its syncs.
type syncCounting struct {
	Files
	mu    sync.Mutex
	syncs map[string][]int64
}

func (c *syncCounting) Append(name string) (WriteFile, error) {
	info, err := c.Files.Stat(name)
	if err != nil {
		return nil, err
	}
	f, err := c.Files.Append(name)
	if err != nil {
		return nil, err
	}
	return &countedFile{WriteFile: f, c: c, name: name, size: info.Size()}, nil
}

func (c *syncCounting) syncsOf(name string) []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.syncs[name]
}

// countedFile is a file of a syncCounting, and its size.
type countedFile struct {
	WriteFile
	c    *syncCounting
	name string
	size int64
}

func (f *countedFile) Write(p []byte) (int, error) {
	n, err := f.WriteFile.Write(p)
	f.size += int64(n)
	return n, err
}

func (f *countedFile) Sync() error {
	f.c.mu.Lock()
	f.c.syncs[f.name] = append(f.c.syncs[f.name], f.size)
	f.c.mu.Unlock()
	return f.WriteFile.Sync()
}

func TestALargeUploadSyncsEvery32MiB(t *testing.T) {
	files := &syncCounting{Files: dirFiles(t.TempDir()), syncs: map[string][]int64{}}
	r, _ := serve(t, files, clock.Real())
	location := r.startUpload("team/app")
	resp, body := r.call("PATCH", location, make([]byte, 70<<20))
	wantStatus(t, resp, body, http.StatusAccepted)

	got := files.syncsOf("uploads/" + path.Base(location))
	if want := []int64{32 << 20, 64 << 20, 70 << 20}; !slices.Equal(got, want) {
		t.Errorf("the upload was synced at sizes %v, want %v", got, want)
	}
}

// raceWait is how long finishRace's read-back waits for a chunk. Only a
// registry that lets a chunk in while an upload finishes adds one within it,
// so on a slow machine the wait can miss that fault, never invent it.
const raceWait = 300 * time.Millisecond

// finishRace is a Files whose read-back of an upload, as it finishes, opens
// the file, then waits for a chunk to be added to it, or raceWait.
type finishRace struct {
	Files
	opened, appended     sync.Once
	openedCh, appendedCh chan struct{}
}

func (f *finishRace) Open(name string) (ReadFile, error) {
	file, err := f.Files.Open(name)
	if err != nil || !strings.HasPrefix(name, "uploads/") {
		return file, err
	}
	f.opened.Do(func() { close(f.openedCh) })
	select {
	case <-f.appendedCh:
	case <-time.After(raceWait):
	}
	return file, nil
}

func (f *finishRace) Append(name string) (WriteFile, error) {
	file, err := f.Files.Append(name)
	if err != nil {
		return nil, err
	}
	return &raceChunk{WriteFile: file, f: f}, nil
}

// raceChunk is a chunk being added under a finishRace.
type raceChunk struct {
	WriteFile
	f *finishRace
}

func (c *raceChunk) Close() error {
	err := c.WriteFile.Close()
	select {
	case <-c.f.openedCh:
		c.f.appended.Do(func() { close(c.f.appendedCh) })
	default: // a chunk before the finish began
	}
	return err
}

// A chunk sent while the upload finishes must not land in the blob after its
// digest was checked.
func TestAChunkDuringTheFinishStaysOutOfTheBlob(t *testing.T) {
	files := &finishRace{Files: dirFiles(t.TempDir()), openedCh: make(chan struct{}), appendedCh: make(chan struct{})}
	r, _ := serve(t, files, clock.Real())
	data := []byte("the whole blob")
	resp, body := r.call("PATCH", r.startUpload("team/app"), data)
	wantStatus(t, resp, body, http.StatusAccepted)
	location := resp.Header.Get("Location")

	var calls sync.WaitGroup
	var finished, patched *http.Response
	var finishErr, patchErr error
	calls.Go(func() { finished, _, finishErr = r.send("PUT", location+"?digest="+sha(data), nil) })
	<-files.openedCh
	calls.Go(func() { patched, _, patchErr = r.send("PATCH", location, []byte(" and more")) })
	calls.Wait()
	if finishErr != nil || patchErr != nil {
		t.Fatalf("the finish failed with %v, the chunk with %v", finishErr, patchErr)
	}

	if finished.StatusCode != http.StatusCreated {
		t.Errorf("the finish answered %s, want 201", finished.Status)
	}
	if patched.StatusCode != http.StatusNotFound {
		t.Errorf("the chunk after the finish answered %s, want 404", patched.Status)
	}
	r.wantBlob("team/app", data)
}

// loggedRegistry serves a registry over files, logging to lines, and
// returns it with its Server.
func loggedRegistry(t *testing.T, files Files, lines *logtest.Lines) (testRegistry, *Server) {
	t.Helper()
	s := New(files, clock.Real(), slog.New(lines))
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return testRegistry{t, srv.URL}, s
}

// errorMessage is the message of the one error in body, the protocol's JSON.
func errorMessage(t *testing.T, body []byte) string {
	t.Helper()
	var e errorsBody
	if err := json.Unmarshal(body, &e); err != nil || len(e.Errors) != 1 {
		t.Fatalf("the answer %s isn't one error in the protocol's JSON", body)
	}
	return e.Errors[0].Message
}

// fullDisk is a Files whose disk is full once a file opened to append to
// holds size bytes: a write past them fails with ENOSPC, as a full disk's
// does. With removeErr set, every Remove fails with it.
type fullDisk struct {
	Files
	size      int64
	removeErr error
}

func (d fullDisk) Remove(name string) error {
	if d.removeErr != nil {
		return d.removeErr
	}
	return d.Files.Remove(name)
}

func (d fullDisk) Append(name string) (WriteFile, error) {
	info, err := d.Files.Stat(name)
	if err != nil {
		return nil, err
	}
	f, err := d.Files.Append(name)
	if err != nil {
		return nil, err
	}
	return &fullFile{WriteFile: f, name: name, room: d.size - info.Size()}, nil
}

// fullFile is a file of a fullDisk, and the bytes it has room for.
type fullFile struct {
	WriteFile
	name string
	room int64
}

func (f *fullFile) Write(p []byte) (int, error) {
	n, err := f.WriteFile.Write(p[:min(int64(len(p)), max(f.room, 0))])
	f.room -= int64(n)
	if err == nil && n < len(p) {
		err = &fs.PathError{Op: "write", Path: f.name, Err: syscall.ENOSPC}
	}
	return n, err
}

// wantNoSpace checks that resp answered that the disk is full, in the
// protocol's error, with a status whose message the client shows.
func wantNoSpace(t *testing.T, resp *http.Response, body []byte) {
	t.Helper()
	wantError(t, resp, body, http.StatusRequestEntityTooLarge, "BLOB_UPLOAD_INVALID")
	if got, want := errorMessage(t, body), "no space on the node in charge"; got != want {
		t.Errorf("%s %s says %q, want %q", resp.Request.Method, resp.Request.URL.Path, got, want)
	}
}

// wantFullDiskLogged checks that lines are calls warning of the full disk,
// one for each of calls, and nothing else.
func wantFullDiskLogged(t *testing.T, lines []string, calls int) {
	t.Helper()
	for _, line := range lines {
		if !strings.HasPrefix(line, "WARN the registry's disk is full") || !strings.Contains(line, "no space left on device") {
			t.Errorf("logged %q, want a warning of the full disk", line)
		}
	}
	if len(lines) != calls {
		t.Errorf("logged %q, want a warning of the full disk for each of %d calls", lines, calls)
	}
}

// An upload that fills the disk is deleted at once, rather than kept a day
// on every copy of the folder, its client is told why, and the full disk is
// logged.
func TestAnUploadThatFillsTheDiskIsDeleted(t *testing.T) {
	dir := t.TempDir()
	lines := &logtest.Lines{}
	r, _ := loggedRegistry(t, fullDisk{Files: dirFiles(dir), size: 16}, lines)

	location := r.startUpload("team/app")
	resp, body := r.call("PATCH", location, []byte("ten bytes!"))
	wantStatus(t, resp, body, http.StatusAccepted)
	resp, body = r.call("PATCH", location, []byte("ten more.."))
	wantNoSpace(t, resp, body)
	resp, body = r.call("GET", location, nil)
	wantError(t, resp, body, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN")

	// Whole in the POST, too.
	big := []byte("a blob larger than the disk's room")
	resp, body = r.call("POST", "/v2/team/app/blobs/uploads/?digest="+sha(big), big)
	wantNoSpace(t, resp, body)

	left, err := os.ReadDir(filepath.Join(dir, uploadsDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range left {
		t.Errorf("the full disk left the upload file %s", e.Name())
	}
	wantFullDiskLogged(t, lines.Take(), 2)
}

// noRoom is a Files on a disk with no room for another file: a file made
// anew, or a blob renamed into its folder, fails with ENOSPC.
type noRoom struct{ Files }

func (noRoom) Create(name string) (WriteFile, error) {
	return nil, &fs.PathError{Op: "create", Path: name, Err: syscall.ENOSPC}
}

func (f noRoom) Rename(from, to string) error {
	if strings.HasPrefix(to, blobsDir+"/") {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: syscall.ENOSPC}
	}
	return f.Files.Rename(from, to)
}

// A disk with no room left fails an upload as it starts, or as it
// finishes, as it fails a chunk: the client is told the disk is full, the
// upload that can't finish is deleted, and the full disk is logged.
func TestAFullDiskFailsAnUploadsStartAndFinish(t *testing.T) {
	dir := dirFiles(t.TempDir())
	r, _ := serve(t, dir, clock.Real())
	layer := []byte("a layer the disk has no room for")
	location := r.startUpload("team/app")
	resp, body := r.call("PATCH", location, layer)
	wantStatus(t, resp, body, http.StatusAccepted)

	lines := &logtest.Lines{}
	full, _ := loggedRegistry(t, noRoom{dir}, lines)
	resp, body = full.call("POST", "/v2/team/app/blobs/uploads/", nil)
	wantNoSpace(t, resp, body)
	resp, body = full.call("PUT", location+"?digest="+sha(layer), nil)
	wantNoSpace(t, resp, body)
	resp, body = r.call("GET", location, nil)
	wantError(t, resp, body, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN")
	wantFullDiskLogged(t, lines.Take(), 2)
}

// A full disk is logged though the upload it failed can't be deleted, as
// the folder can't be reached any more either: the call is answered 503,
// which its client retries.
func TestAFullDiskIsLoggedWhenTheFolderIsGoneToo(t *testing.T) {
	lines := &logtest.Lines{}
	r, _ := loggedRegistry(t, fullDisk{Files: dirFiles(t.TempDir()), size: 4, removeErr: errGone}, lines)
	location := r.startUpload("team/app")
	resp, body := r.call("PATCH", location, []byte("more than four bytes"))
	wantError(t, resp, body, http.StatusServiceUnavailable, CodeUnavailable)
	if got := errorMessage(t, body); got != unavailableMessage {
		t.Errorf("the 503 says %q, want only %q", got, unavailableMessage)
	}
	logged := lines.Take()
	if len(logged) != 2 {
		t.Fatalf("logged %q, want the full disk, then the 503", logged)
	}
	wantFullDiskLogged(t, logged[:1], 1)
	if !strings.HasPrefix(logged[1], "INFO a registry call was answered unavailable") {
		t.Errorf("logged %q, want the 503, at INFO", logged[1])
	}
}

// A call whose client goes away while it sends its body is the client's
// failure, not the registry's: it is logged at INFO, not as an ERROR, and
// its answer says nothing of the read's failure, which the log has.
func TestABodyCutShortIsTheClients(t *testing.T) {
	lines := &logtest.Lines{}
	r, s := loggedRegistry(t, dirFiles(t.TempDir()), lines)
	location := r.startUpload("team/app")

	gone := errors.New("the client went away")
	for _, req := range []*http.Request{
		httptest.NewRequest("PATCH", location, io.MultiReader(strings.NewReader("half a chunk"), iotest.ErrReader(gone))),
		httptest.NewRequest("PUT", "/v2/team/app/manifests/1.0", io.MultiReader(strings.NewReader(`{"schema`), iotest.ErrReader(gone))),
	} {
		req.Header.Set("Content-Type", registry.OCIManifest)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		resp := rec.Result()
		resp.Request = req
		wantError(t, resp, rec.Body.Bytes(), http.StatusBadRequest, "SIZE_INVALID")
		if got, want := errorMessage(t, rec.Body.Bytes()), "the call's body was cut short"; got != want {
			t.Errorf("%s %s says %q, want only %q", req.Method, req.URL.Path, got, want)
		}
	}
	logged := lines.Take()
	if len(logged) != 2 {
		t.Errorf("logged %q, want a line for each call", logged)
	}
	for _, line := range logged {
		if !strings.HasPrefix(line, "INFO a registry call's body was cut short") || !strings.Contains(line, "the client went away") {
			t.Errorf("logged %q, want the body cut short, at INFO", line)
		}
	}
}

// A body whose read fails unavailable, as the server stops reading it, is
// no failure of its client's: the call is answered 503, which the client
// retries.
func TestABodyTheServerStopsReadingIsUnavailable(t *testing.T) {
	lines := &logtest.Lines{}
	r, s := loggedRegistry(t, dirFiles(t.TempDir()), lines)
	req := httptest.NewRequest("PATCH", r.startUpload("team/app"), io.MultiReader(strings.NewReader("half a chunk"), iotest.ErrReader(errGone)))
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	resp := rec.Result()
	resp.Request = req
	wantError(t, resp, rec.Body.Bytes(), http.StatusServiceUnavailable, CodeUnavailable)
	if logged := lines.Take(); len(logged) != 1 || !strings.HasPrefix(logged[0], "INFO a registry call was answered unavailable") || strings.Contains(logged[0], "cut short") {
		t.Errorf("logged %q, want the 503 alone, not a body cut short", logged)
	}
}

// brokenStat is a Files whose every Stat fails, as a broken disk's.
type brokenStat struct{ Files }

func (brokenStat) Stat(string) (fs.FileInfo, error) {
	return nil, errors.New("the disk at /srv/registry is gone")
}

// A failure the protocol has no code for is answered 500 UNKNOWN, saying
// only "internal error", as the daemon answers its own: the log has why,
// and the client learns nothing of the node.
func TestAFailureTellsTheClientNothing(t *testing.T) {
	lines := &logtest.Lines{}
	r, _ := loggedRegistry(t, brokenStat{dirFiles(t.TempDir())}, lines)
	resp, body := r.call("GET", "/v2/team/app/blobs/uploads/6f1c2b0e-3d4a-4e5f-8a9b-0c1d2e3f4a5b", nil)
	wantError(t, resp, body, http.StatusInternalServerError, CodeUnknown)
	if got := errorMessage(t, body); got != "internal error" {
		t.Errorf("the failure's answer says %q, want only %q", got, "internal error")
	}
	if logged := lines.Take(); len(logged) != 1 || !strings.HasPrefix(logged[0], "ERROR registry call failed") || !strings.Contains(logged[0], "the disk at /srv/registry is gone") {
		t.Errorf("logged %q, want the failure, at ERROR", logged)
	}
}

// A manifest read by its tag says when the tag was last put; one read by
// its digest says no time.
func TestAManifestByTagSaysWhenItWasPut(t *testing.T) {
	r := newRegistry(t)
	before := time.Now().Add(-time.Second).Truncate(time.Second)
	m := r.pushImage("team/app", "1.0", []byte("config"), []byte("layer"))
	resp, body := r.call("GET", "/v2/team/app/manifests/1.0", nil)
	wantStatus(t, resp, body, http.StatusOK)
	if put, err := http.ParseTime(resp.Header.Get("Last-Modified")); err != nil || put.Before(before) || put.After(time.Now()) {
		t.Errorf("Last-Modified by tag = %q (%v), want now", resp.Header.Get("Last-Modified"), err)
	}
	resp, body = r.call("GET", "/v2/team/app/manifests/"+sha(m), nil)
	wantStatus(t, resp, body, http.StatusOK)
	if got := resp.Header.Get("Last-Modified"); got != "" {
		t.Errorf("Last-Modified by digest = %q, want none", got)
	}
}
