package ociregistry

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/registry"
)

// sweep runs s's sweep, failing the test when it fails.
func sweep(t *testing.T, s *Server, pinned ...Pinned) {
	t.Helper()
	if err := s.Sweep(t.Context(), pinned); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
}

// wantGone checks that GET path answers 404 with the protocol's code.
func (r testRegistry) wantGone(path, code string) {
	r.t.Helper()
	resp, body := r.call("GET", path, nil)
	wantError(r.t, resp, body, http.StatusNotFound, code)
}

// wantManifest checks that repo serves the manifest ref.
func (r testRegistry) wantManifest(repo, ref string) {
	r.t.Helper()
	resp, body := r.call("GET", "/v2/"+repo+"/manifests/"+ref, nil)
	wantStatus(r.t, resp, body, http.StatusOK)
}

// leave writes a file under dir as a failure would leave it.
func leave(t *testing.T, dir, name string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("half"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSweepDeletesWhatNoTagNamesAfterAnHour(t *testing.T) {
	dir := t.TempDir()
	clk := clock.NewFake(time.Now())
	r, s := serve(t, dirFiles(dir), clk)

	shared := []byte("a layer both images have")
	oldConfig, oldLayer := []byte(`{"image":"old"}`), []byte("a layer only the old image has")
	keptConfig, keptLayer := []byte(`{"image":"kept"}`), []byte("a layer only the kept image has")
	old := r.pushImage("team/app", "1.0", oldConfig, shared, oldLayer)
	r.pushImage("team/app", "2.0", keptConfig, shared, keptLayer)

	// An index, tagged, and the manifest it names, by digest alone.
	childConfig, childLayer := []byte(`{"image":"child"}`), []byte("the child's layer")
	r.pushBlob("other/app", childConfig)
	r.pushBlob("other/app", childLayer)
	child := manifestOf(childConfig, childLayer)
	resp, body := r.putManifest("other/app", sha(child), registry.OCIManifest, child)
	wantStatus(t, resp, body, http.StatusCreated)
	resp, body = r.putManifest("other/app", "1.0", registry.OCIIndex, indexOf(child))
	wantStatus(t, resp, body, http.StatusCreated)

	// What a failure leaves: half-written files of a blob and of a tag.
	leave(t, dir, tempName(blobFile(digestOf([]byte("half")))))
	leave(t, dir, tempName("repositories/team+app/tags/3.0"))
	r.wantJSON("/v2/team/app/tags/list", `{"name":"team/app","tags":["1.0","2.0"]}`)

	resp, body = r.call("DELETE", "/v2/team/app/manifests/1.0", nil)
	wantStatus(t, resp, body, http.StatusAccepted)

	// Within the hour, the untagged manifest and its blobs stay.
	sweep(t, s)
	r.wantManifest("team/app", sha(old))
	r.wantBlob("team/app", oldConfig)
	r.wantBlob("team/app", oldLayer)

	clk.Advance(BlobGrace + time.Minute)
	sweep(t, s)
	r.wantGone("/v2/team/app/manifests/"+sha(old), "MANIFEST_UNKNOWN")
	r.wantGone("/v2/team/app/blobs/"+sha(oldConfig), "BLOB_UNKNOWN")
	r.wantGone("/v2/team/app/blobs/"+sha(oldLayer), "BLOB_UNKNOWN")
	// The layer another tag's manifest names stays, with that image.
	r.wantManifest("team/app", "2.0")
	for _, b := range [][]byte{keptConfig, shared, keptLayer} {
		r.wantBlob("team/app", b)
	}
	// The manifest the tagged index names stays, and what it names.
	r.wantManifest("other/app", "1.0")
	r.wantManifest("other/app", sha(child))
	r.wantBlob("other/app", childConfig)
	r.wantBlob("other/app", childLayer)

	// Once no tag is left, everything goes, the repositories too.
	for _, tag := range []string{"team/app/manifests/2.0", "other/app/manifests/1.0"} {
		resp, body = r.call("DELETE", "/v2/"+tag, nil)
		wantStatus(t, resp, body, http.StatusAccepted)
	}
	clk.Advance(BlobGrace + time.Minute)
	sweep(t, s)
	r.wantJSON("/v2/_catalog", `{"repositories":[]}`)
	r.wantGone("/v2/team/app/tags/list", "NAME_UNKNOWN")
	left, err := os.ReadDir(filepath.Join(dir, "blobs", "sha256"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range left {
		t.Errorf("the sweep left the blob file %s", e.Name())
	}
}

// An image that is pinned is kept, though its tag names another now, with the
// images its index names; and goes once it isn't pinned. A pinned image that
// the registry doesn't have, and one of a repository it doesn't have, stop no
// sweep.
func TestSweepKeepsPinnedImages(t *testing.T) {
	clk := clock.NewFake(time.Now())
	r, s := serve(t, dirFiles(t.TempDir()), clk)
	config, layer := []byte(`{"image":"old"}`), []byte("the old image's layer")
	r.pushBlob("team/app", config)
	r.pushBlob("team/app", layer)
	child := manifestOf(config, layer)
	resp, body := r.putManifest("team/app", sha(child), registry.OCIManifest, child)
	wantStatus(t, resp, body, http.StatusCreated)
	index := indexOf(child)
	resp, body = r.putManifest("team/app", "latest", registry.OCIIndex, index)
	wantStatus(t, resp, body, http.StatusCreated)
	r.pushImage("team/app", "latest", []byte(`{"image":"new"}`))

	gone := sha([]byte("an image deleted by its digest"))
	clk.Advance(BlobGrace + time.Minute)
	sweep(t, s, Pinned{"team/app", sha(index)}, Pinned{"team/app", gone}, Pinned{"team/gone", gone})
	r.wantManifest("team/app", sha(index))
	r.wantManifest("team/app", sha(child))
	r.wantBlob("team/app", config)
	r.wantBlob("team/app", layer)

	sweep(t, s, Pinned{"team/other", sha(index)})
	r.wantGone("/v2/team/app/manifests/"+sha(index), "MANIFEST_UNKNOWN")
	r.wantGone("/v2/team/app/blobs/"+sha(layer), "BLOB_UNKNOWN")
	r.wantManifest("team/app", "latest")
}

// A push of an index puts the manifests it names before the index, and its
// blobs may be old ones, which nothing named for a while.
func TestSweepKeepsWhatANewManifestNames(t *testing.T) {
	dir := t.TempDir()
	clk := clock.NewFake(time.Now())
	r, s := serve(t, dirFiles(dir), clk)

	config, layer := []byte(`{"os":"linux"}`), []byte("a layer pushed long ago")
	long := clk.Now().Add(-2 * BlobGrace)
	for _, b := range [][]byte{config, layer} {
		r.pushBlob("team/app", b)
		if err := os.Chtimes(filepath.Join(dir, "blobs", "sha256", sha(b)[len("sha256:"):]), long, long); err != nil {
			t.Fatal(err)
		}
	}
	child := manifestOf(config, layer)
	resp, body := r.putManifest("team/app", sha(child), registry.OCIManifest, child)
	wantStatus(t, resp, body, http.StatusCreated)

	sweep(t, s)
	r.wantBlob("team/app", config)
	r.wantBlob("team/app", layer)
	resp, body = r.putManifest("team/app", "1.0", registry.OCIIndex, indexOf(child))
	wantStatus(t, resp, body, http.StatusCreated)
}

// A tag's manifest goes only after the tag: a tag without one is a broken
// folder, and the sweep deletes nothing from it.
func TestSweepRefusesATagWithoutItsManifest(t *testing.T) {
	dir := t.TempDir()
	clk := clock.NewFake(time.Now())
	r, s := serve(t, dirFiles(dir), clk)
	config := []byte(`{"os":"linux"}`)
	manifest := r.pushImage("team/app", "1.0", config)
	if err := os.Remove(filepath.Join(dir, "repositories", "team+app", "manifests", "sha256", sha(manifest)[len("sha256:"):])); err != nil {
		t.Fatal(err)
	}

	clk.Advance(BlobGrace + time.Minute)
	if err := s.Sweep(t.Context(), nil); err == nil {
		t.Fatal("Sweep passed a tag without its manifest")
	}
	r.wantBlob("team/app", config)
	r.wantBlob("team/app", manifest)
}

func TestSweepDeletesUploadsAfterADay(t *testing.T) {
	clk := clock.NewFake(time.Now())
	r, s := serve(t, dirFiles(t.TempDir()), clk)
	location := r.startUpload("team/app")
	resp, body := r.call("PATCH", location, []byte("the first chunk"))
	wantStatus(t, resp, body, http.StatusAccepted)

	clk.Advance(UploadGrace - time.Minute)
	sweep(t, s)
	resp, body = r.call("GET", location, nil)
	wantStatus(t, resp, body, http.StatusNoContent)

	clk.Advance(2 * time.Minute)
	sweep(t, s)
	r.wantGone(location, "BLOB_UPLOAD_UNKNOWN")
}

// A push uploads its layers at once: a small one finishes early, and keeps
// the time of its last write, while a large one goes on for hours. The
// finished one is kept, though nothing names it and it is old, while any
// upload has been written within BlobGrace; once none has, it goes.
func TestSweepKeepsOldBlobsWhileAnUploadIsWritten(t *testing.T) {
	dir := t.TempDir()
	clk := clock.NewFake(time.Now())
	r, s := serve(t, dirFiles(dir), clk)

	early := []byte("a small layer, finished long ago")
	r.pushBlob("team/app", early)
	long := clk.Now().Add(-2 * BlobGrace)
	if err := os.Chtimes(filepath.Join(dir, "blobs", "sha256", sha(early)[len("sha256:"):]), long, long); err != nil {
		t.Fatal(err)
	}
	location := r.startUpload("team/app")
	resp, body := r.call("PATCH", location, []byte("a large layer's latest chunk"))
	wantStatus(t, resp, body, http.StatusAccepted)

	sweep(t, s)
	r.wantBlob("team/app", early)

	clk.Advance(BlobGrace + time.Minute)
	sweep(t, s)
	r.wantGone("/v2/team/app/blobs/"+sha(early), "BLOB_UNKNOWN")
	resp, body = r.call("GET", location, nil)
	wantStatus(t, resp, body, http.StatusNoContent)
}

// backdate sets the times of the files of the layout at names, in dir, to
// long before clk's time, as a push that began long ago wrote them.
func backdate(t *testing.T, clk clock.Clock, dir string, names ...string) {
	t.Helper()
	long := clk.Now().Add(-2 * BlobGrace)
	for _, name := range names {
		if err := os.Chtimes(filepath.Join(dir, filepath.FromSlash(name)), long, long); err != nil {
			t.Fatal(err)
		}
	}
}

// teamApp is the repository team/app.
func teamApp(t *testing.T) repository {
	t.Helper()
	repo, err := parseName("team/app")
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

// A push's last layer finishes, and leaves no upload, before its manifest
// is put: the layers it finished long before are kept while that one is
// recent, and the manifest is put.
func TestSweepKeepsAPushsLayersUntilItsManifest(t *testing.T) {
	dir := t.TempDir()
	clk := clock.NewFake(time.Now())
	r, s := serve(t, dirFiles(dir), clk)
	config, early, last := []byte(`{"os":"linux"}`), []byte("a layer finished long ago"), []byte("the push's last layer")
	r.pushBlob("team/app", config)
	r.pushBlob("team/app", early)
	backdate(t, clk, dir, blobFile(digest(sha(config))), blobFile(digest(sha(early))))
	r.pushBlob("team/app", last)

	sweep(t, s)
	resp, body := r.putManifest("team/app", "1.0", registry.OCIManifest, manifestOf(config, early, last))
	wantStatus(t, resp, body, http.StatusCreated)
}

// A push for several platforms puts each platform's manifest by its digest,
// then the index that names them: an earlier platform's, put long before,
// is kept while the push is recent, with what it names. Once nothing has
// been written for BlobGrace, everything no tag names goes.
func TestSweepKeepsAnEarlierPlatformWhileThePushIsRecent(t *testing.T) {
	dir := t.TempDir()
	clk := clock.NewFake(time.Now())
	r, s := serve(t, dirFiles(dir), clk)
	repo := teamApp(t)
	amdConfig, amdLayer := []byte(`{"architecture":"amd64"}`), []byte("the amd64 layer")
	r.pushBlob("team/app", amdConfig)
	r.pushBlob("team/app", amdLayer)
	amd := manifestOf(amdConfig, amdLayer)
	resp, body := r.putManifest("team/app", sha(amd), registry.OCIManifest, amd)
	wantStatus(t, resp, body, http.StatusCreated)
	backdate(t, clk, dir,
		blobFile(digest(sha(amdConfig))), blobFile(digest(sha(amdLayer))),
		blobFile(digest(sha(amd))), repo.manifestLink(digest(sha(amd))))
	armConfig, armLayer := []byte(`{"architecture":"arm64"}`), []byte("the arm64 layer")
	r.pushBlob("team/app", armConfig)
	r.pushBlob("team/app", armLayer)

	sweep(t, s)
	arm := manifestOf(armConfig, armLayer)
	resp, body = r.putManifest("team/app", sha(arm), registry.OCIManifest, arm)
	wantStatus(t, resp, body, http.StatusCreated)
	resp, body = r.putManifest("team/app", "1.0", registry.OCIIndex, indexOf(amd, arm))
	wantStatus(t, resp, body, http.StatusCreated)

	resp, body = r.call("DELETE", "/v2/team/app/manifests/1.0", nil)
	wantStatus(t, resp, body, http.StatusAccepted)
	sweep(t, s)
	r.wantManifest("team/app", sha(amd))
	clk.Advance(BlobGrace + time.Minute)
	sweep(t, s)
	r.wantJSON("/v2/_catalog", `{"repositories":[]}`)
	left, err := os.ReadDir(filepath.Join(dir, blobsDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range left {
		t.Errorf("the sweep left the blob file %s", e.Name())
	}
}
