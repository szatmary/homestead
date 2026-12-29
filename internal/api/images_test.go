package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
)

// registryFake is the cluster's registry as ImagesService reads it, over the
// calls it makes: the catalog, a repository's tags, a manifest by tag or by
// digest, and the deletion of a tag.
type registryFake struct {
	mu sync.Mutex
	// tags holds the digest each tag names, by repository, then tag.
	tags map[string]map[string]string
	// manifests holds every manifest, by digest.
	manifests map[string]fakeManifest
	// goneRepositories are named by the catalog, and have no tags to list,
	// as a repository the sweep deleted since the catalog was read.
	goneRepositories []string
	// goneTags are listed with their repository's tags, and name no
	// manifest, as tags deleted since the tags were listed; by repository.
	goneTags map[string][]string
	// pushed is when a tag was pushed, by "repository:tag"; start if unset.
	pushed map[string]time.Time
	// status, when not 0, is the status every call is answered with.
	status int
	// calls are the calls made, as "METHOD path".
	calls []string
}

// fakeManifest is a manifest's media type and bytes.
type fakeManifest struct {
	mediaType string
	body      []byte
}

func newRegistryFake() *registryFake {
	return &registryFake{tags: map[string]map[string]string{}, manifests: map[string]fakeManifest{}, pushed: map[string]time.Time{}, goneTags: map[string][]string{}}
}

// client is the client ImagesService calls the registry through: every call
// reaches the fake, whatever host its URL names, as the daemon's client of
// the registry sends every call to the copy in charge.
func (f *registryFake) client() *http.Client {
	return &http.Client{Transport: handlerTransport{f}}
}

// handlerTransport is a RoundTripper that has an http.Handler answer each
// request.
type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, req)
	return rec.Result(), nil
}

// failingTransport is a RoundTripper whose every call fails with err, as
// the daemon's client of the registry fails while no copy is in charge.
type failingTransport struct{ err error }

func (t failingTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, t.err }

var (
	tagsPath     = regexp.MustCompile(`^/v2/(.+)/tags/list$`)
	manifestPath = regexp.MustCompile(`^/v2/(.+)/manifests/([^/]+)$`)
)

func (f *registryFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	if f.status != 0 {
		writeRegistryError(w, f.status, "UNAVAILABLE")
		return
	}
	if r.URL.Path == "/v2/_catalog" && r.Method == http.MethodGet {
		var repositories []string
		for repo := range f.tags {
			repositories = append(repositories, repo)
		}
		writeRegistryJSON(w, map[string][]string{"repositories": append(repositories, f.goneRepositories...)})
		return
	}
	if m := tagsPath.FindStringSubmatch(r.URL.Path); m != nil && r.Method == http.MethodGet {
		tags, ok := f.tags[m[1]]
		if !ok {
			writeRegistryError(w, http.StatusNotFound, "NAME_UNKNOWN")
			return
		}
		var names []string
		for tag := range tags {
			names = append(names, tag)
		}
		writeRegistryJSON(w, map[string]any{"name": m[1], "tags": append(names, f.goneTags[m[1]]...)})
		return
	}
	m := manifestPath.FindStringSubmatch(r.URL.Path)
	if m == nil {
		writeRegistryError(w, http.StatusNotFound, "UNSUPPORTED")
		return
	}
	repo, ref := m[1], m[2]
	switch r.Method {
	case http.MethodGet:
		d := ref
		if !strings.HasPrefix(ref, "sha256:") {
			d = f.tags[repo][ref]
		}
		manifest, ok := f.manifests[d]
		if !ok {
			writeRegistryError(w, http.StatusNotFound, "MANIFEST_UNKNOWN")
			return
		}
		if !strings.Contains(r.Header.Get("Accept"), manifest.mediaType) {
			writeRegistryError(w, http.StatusNotFound, "MANIFEST_UNKNOWN")
			return
		}
		w.Header().Set("Content-Type", manifest.mediaType)
		if d != ref {
			pushed, ok := f.pushed[repo+":"+ref]
			if !ok {
				pushed = start
			}
			w.Header().Set("Last-Modified", pushed.UTC().Format(http.TimeFormat))
		}
		w.Write(manifest.body)
	case http.MethodDelete:
		if _, ok := f.tags[repo][ref]; !ok {
			writeRegistryError(w, http.StatusNotFound, "MANIFEST_UNKNOWN")
			return
		}
		delete(f.tags[repo], ref)
		w.WriteHeader(http.StatusAccepted)
	default:
		writeRegistryError(w, http.StatusMethodNotAllowed, "UNSUPPORTED")
	}
}

func writeRegistryJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func writeRegistryError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{{"code": code, "message": "the fake's " + code}}})
}

// put stores m, a manifest of mediaType, under tag in repo, or by its digest
// alone when tag is empty, and returns its digest.
func (f *registryFake) put(t *testing.T, repo, tag, mediaType string, m map[string]any) string {
	t.Helper()
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	d := digestOf(body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.manifests[d] = fakeManifest{mediaType: mediaType, body: body}
	if f.tags[repo] == nil {
		f.tags[repo] = map[string]string{}
	}
	if tag != "" {
		f.tags[repo][tag] = d
	}
	return d
}

func (f *registryFake) callsMade() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// blob is the descriptor of a blob of size bytes, whose digest is made from
// name.
func blob(name string, size int) map[string]any {
	return map[string]any{"mediaType": "application/octet-stream", "digest": digestOf([]byte(name)), "size": size}
}

// imageOf is an image's manifest: its configuration, and its layers.
func imageOf(config map[string]any, layers ...map[string]any) map[string]any {
	return map[string]any{"schemaVersion": 2, "config": config, "layers": layers}
}

// indexOf is an index of the images whose manifests' digests are given.
func indexOf(manifests ...string) map[string]any {
	var entries []map[string]any
	for _, d := range manifests {
		entries = append(entries, map[string]any{"mediaType": registry.OCIManifest, "digest": d, "size": 1, "platform": map[string]string{"os": "linux", "architecture": "arm64"}})
	}
	return map[string]any{"schemaVersion": 2, "manifests": entries}
}

// imagesFixture is an ImagesService on a node whose hostname is node-a, at
// port 7443, which reads reg.
func imagesFixture(t *testing.T, reg *http.Client) imagesService {
	t.Helper()
	n := newFakeNode(t)
	self, ok, err := records.Node(n.st, n.id)
	if err != nil || !ok {
		t.Fatalf("the node's own record = %v, %v", ok, err)
	}
	self.Hostname = "node-a"
	n.putNode(t, self)
	return imagesService{node: n, registry: reg, port: "7443", recipes: recipesOver(t, &recipeServicesStub{}), updates: n.updates}
}

// List lists each tag, by repository, the latest pushed first, with the digest
// of its manifest or index, and its image's size: its configuration and layers,
// or for an index, its images'. The total counts a layer that two tags share
// once. Remove deletes a tag alone: the layer its image shares stays counted.
func TestImagesListAndRemove(t *testing.T) {
	reg := newRegistryFake()
	base := blob("base", 4_000_000)
	one := reg.put(t, "team/app", "1.0", registry.OCIManifest, imageOf(blob("config 1.0", 1_000), base, blob("app 1.0", 2_000_000)))
	amd64 := reg.put(t, "team/app", "", registry.OCIManifest, imageOf(blob("config amd64", 1_000), base, blob("app 2.0", 3_000_000)))
	arm64 := reg.put(t, "team/app", "", registry.OCIManifest, imageOf(blob("config arm64", 1_000), blob("app 2.0 arm64", 5_000_000)))
	two := reg.put(t, "team/app", "2.0", registry.OCIIndex, indexOf(amd64, arm64))
	tool := reg.put(t, "other/tool", "latest", registry.DockerManifest, imageOf(blob("config tool", 500), blob("tool", 700)))
	reg.pushed["team/app:1.0"] = start.Add(-time.Hour)
	// A platform of a build under way, which List leaves out.
	reg.put(t, "team/app", "_building-arm64", registry.OCIManifest, imageOf(blob("config amd64", 1_000), base))
	s := imagesFixture(t, reg.client())

	list := func(what string, want []*pb.Image, total uint64) {
		t.Helper()
		resp, err := s.List(t.Context(), &pb.ImagesServiceListRequest{})
		if err != nil {
			t.Fatalf("List %s: %v", what, err)
		}
		if !protoSliceEqual(resp.GetImages(), want) {
			t.Errorf("List %s lists %v, want %v", what, resp.GetImages(), want)
		}
		if resp.GetTotalBytes() != total {
			t.Errorf("List %s says %d bytes in all, want %d", what, resp.GetTotalBytes(), total)
		}
		if resp.GetPushAddress() != "node-a.local:7443" {
			t.Errorf("List %s says to push to %q, want node-a.local:7443", what, resp.GetPushAddress())
		}
	}
	toolImage := &pb.Image{Repository: "other/tool", Tag: "latest", Digest: tool, SizeBytes: 1_200, PushedAt: timestamppb.New(start)}
	twoImage := &pb.Image{Repository: "team/app", Tag: "2.0", Digest: two, SizeBytes: 7_001_000 + 5_001_000, PushedAt: timestamppb.New(start)}
	list("of three tags", []*pb.Image{
		toolImage,
		twoImage,
		{Repository: "team/app", Tag: "1.0", Digest: one, SizeBytes: 6_001_000, PushedAt: timestamppb.New(start.Add(-time.Hour))},
	}, 1_200+6_001_000+3_001_000+5_001_000)

	if _, err := s.Remove(t.Context(), &pb.ImagesServiceRemoveRequest{Repository: "team/app", Tag: "1.0"}); err != nil {
		t.Fatalf("Remove = %v", err)
	}
	list("once 1.0 is removed", []*pb.Image{toolImage, twoImage}, 1_200+4_000_000+3_001_000+5_001_000)
	_, err := s.Remove(t.Context(), &pb.ImagesServiceRemoveRequest{Repository: "team/app", Tag: "1.0"})
	if e, ok := errors.AsType[*connect.Error](err); !ok || e.Code() != connect.CodeNotFound || e.Message() != "no image team/app:1.0" {
		t.Errorf("Remove of a tag removed = %v, want NotFound: no image team/app:1.0", err)
	}
}

// A repository the sweep deleted after the catalog named it, and a tag
// deleted after its repository's tags were listed, are left out.
func TestImagesListLeavesOutWhatGoesMeanwhile(t *testing.T) {
	reg := newRegistryFake()
	d := reg.put(t, "team/app", "1.0", registry.OCIManifest, imageOf(blob("config", 10), blob("layer", 20)))
	reg.goneRepositories = []string{"team/old"}
	reg.goneTags["team/app"] = []string{"0.9"}
	resp, err := imagesFixture(t, reg.client()).List(t.Context(), &pb.ImagesServiceListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []*pb.Image{{Repository: "team/app", Tag: "1.0", Digest: d, SizeBytes: 30, PushedAt: timestamppb.New(start)}}; !protoSliceEqual(resp.GetImages(), want) || resp.GetTotalBytes() != 30 {
		t.Errorf("List = %v, %d bytes in all; want %v, 30 bytes", resp.GetImages(), resp.GetTotalBytes(), want)
	}
}

// Remove refuses a repository or a tag that breaks the registry's grammar
// as InvalidArgument, before it calls the registry.
func TestImagesRemoveRefusesABadName(t *testing.T) {
	reg := newRegistryFake()
	s := imagesFixture(t, reg.client())
	for _, req := range []*pb.ImagesServiceRemoveRequest{
		{Repository: "Team/App", Tag: "1.0"},
		{Repository: "", Tag: "1.0"},
		{Repository: "team/app", Tag: ""},
		{Repository: "team/app", Tag: "1.0/../../x"},
	} {
		if _, err := s.Remove(t.Context(), req); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("Remove %s:%s = %v, want InvalidArgument", req.GetRepository(), req.GetTag(), err)
		}
	}
	if calls := reg.callsMade(); len(calls) > 0 {
		t.Errorf("the registry was called: %q", calls)
	}
}

// While the registry's copy in charge doesn't answer, or answers 503, as
// while its charge moves, each call is Unavailable, saying why alone: the
// page and the command line say that the registry can't be reached in
// their own words. Another answer it doesn't expect is the node's failure.
func TestImagesUnavailableWhenTheRegistryIsnt(t *testing.T) {
	answering := newRegistryFake()
	answering.status = http.StatusServiceUnavailable
	for what, tc := range map[string]struct {
		client *http.Client
		why    string
	}{
		"no copy in charge": {&http.Client{Transport: failingTransport{errors.New("no copy of the image registry is in charge yet")}}, "no copy of the image registry is in charge yet"},
		"answering 503":     {answering.client(), "it answered 503 Service Unavailable"},
	} {
		s := imagesFixture(t, tc.client)
		_, listErr := s.List(t.Context(), &pb.ImagesServiceListRequest{})
		_, removeErr := s.Remove(t.Context(), &pb.ImagesServiceRemoveRequest{Repository: "team/app", Tag: "1.0"})
		for call, err := range map[string]error{"List": listErr, "Remove": removeErr} {
			if e, ok := errors.AsType[*connect.Error](err); !ok || e.Code() != connect.CodeUnavailable || e.Message() != tc.why {
				t.Errorf("%s with the registry %s = %v, want Unavailable, saying %q alone", call, what, err, tc.why)
			}
		}
	}
	failing := newRegistryFake()
	failing.status = http.StatusInternalServerError
	if _, err := imagesFixture(t, failing.client()).List(t.Context(), &pb.ImagesServiceListRequest{}); err == nil || connect.CodeOf(err) == connect.CodeUnavailable {
		t.Errorf("List with the registry answering 500 = %v, want the node's failure", err)
	}
}

// An index's image deleted by its digest, which the registry allows
// whatever index names it, is left out of the index's size and the total,
// as a tag deleted is: the rest of the list stands.
func TestImagesListLeavesOutAnIndexsMissingImage(t *testing.T) {
	reg := newRegistryFake()
	kept := reg.put(t, "team/app", "", registry.OCIManifest, imageOf(blob("config amd64", 10), blob("layer amd64", 20)))
	index := reg.put(t, "team/app", "1.0", registry.OCIIndex, indexOf(kept, digestOf([]byte("an image deleted by its digest"))))
	resp, err := imagesFixture(t, reg.client()).List(t.Context(), &pb.ImagesServiceListRequest{})
	if err != nil {
		t.Fatalf("List = %v", err)
	}
	if want := []*pb.Image{{Repository: "team/app", Tag: "1.0", Digest: index, SizeBytes: 30, PushedAt: timestamppb.New(start)}}; !protoSliceEqual(resp.GetImages(), want) || resp.GetTotalBytes() != 30 {
		t.Errorf("List = %v, %d bytes in all; want %v, 30 bytes", resp.GetImages(), resp.GetTotalBytes(), want)
	}
}

// List says how each node's copy of the registry's folder stands, as a
// container's view says of its Cluster folders: a push the copy in charge
// alone holds, while no other copy is connected, is not synced.
func TestImagesListSaysHowTheRegistrysCopiesStand(t *testing.T) {
	s := imagesFixture(t, newRegistryFake().client())
	n := s.node.(*fakeNode)
	hub := uuid.New()
	n.addLeaderEligible(t, hub, "hub1")
	n.own(t, records.RegistryName, n.id)
	position := membership.MirrorPosition{Container: records.RegistryName, Folder: records.RegistryFolder, Owner: n.id, Generation: 1, LogNumber: 1, Applied: 7}
	n.setReport(membership.Report{Mirrors: []membership.MirrorPosition{position}})
	n.hear(hub, membership.Report{Mirrors: []membership.MirrorPosition{position}})
	copies := func(what string, want ...clusterCopyRow) {
		t.Helper()
		resp, err := s.List(t.Context(), &pb.ImagesServiceListRequest{})
		if err != nil {
			t.Fatalf("List %s: %v", what, err)
		}
		var got []clusterCopyRow
		for _, c := range resp.GetClusterCopies() {
			got = append(got, clusterCopyRow{c.GetNodeName(), c.GetFolder(), c.GetState()})
		}
		if !slices.Equal(got, want) {
			t.Errorf("List %s gives the copies %v, want %v", what, got, want)
		}
	}
	copies("with both copies up",
		clusterCopyRow{"hub1", records.RegistryFolder, pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC},
		clusterCopyRow{"self", records.RegistryFolder, pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC})

	n.clk.Advance(membership.DownAfter + time.Second)
	position.NotSynced = true
	n.setReport(membership.Report{Mirrors: []membership.MirrorPosition{position}})
	copies("with the other copy down",
		clusterCopyRow{"hub1", records.RegistryFolder, pb.ClusterCopyState_CLUSTER_COPY_STATE_DOWN},
		clusterCopyRow{"self", records.RegistryFolder, pb.ClusterCopyState_CLUSTER_COPY_STATE_NOT_SYNCED})
}
