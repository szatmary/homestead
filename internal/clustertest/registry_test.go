package clustertest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/ociregistry"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
)

// The cluster's registry (daemon/registry.go), which the services in
// charge of its Cluster folder serve, as clients reach it: through any
// node's port, and through a node's loopback port, from its machine.

// registryCluster is a cluster of two leader-eligible nodes, a and b, and a
// worker, w, whose registry answers through a's loopback port: its folder's
// copy in charge, a's, has opened.
func registryCluster(t *testing.T) (c *Cluster, a, b, w *Node) {
	t.Helper()
	c = New(t)
	a = c.Init()
	b = c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
	w = c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
	c.Advance(oneRound)
	c.Eventually(leads(a, a, b, w), "the first node does not lead")
	c.Eventually(func() bool {
		return pullsAt(t, a).try(http.MethodGet, "/v2/", nil, nil).status == http.StatusOK
	}, "the registry does not answer through "+a.Name+"'s loopback port")
	return c, a, b, w
}

// registryClient calls the registry at base, through client, with a Basic
// login if password is set.
type registryClient struct {
	t        *testing.T
	client   *http.Client
	base     string
	password string
}

// pullsAt is a client of the registry at n's loopback port, as a program on
// n's machine calls it.
func pullsAt(t *testing.T, n *Node) *registryClient {
	return &registryClient{t: t, client: &http.Client{Transport: n.pulls}, base: "http://" + n.pullsAddr}
}

// pushesAt is a client of the registry at n's port, as a client at the
// address from calls it, over the public client, which trusts the cluster
// CA.
func (c *Cluster) pushesAt(t *testing.T, n *Node, from string) *registryClient {
	t.Helper()
	caPEM, _ := n.Core.CACertificates()
	client, err := transport.PublicClient(c.net.dialer(from), caPEM, n.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	return &registryClient{t: t, client: client, base: "https://" + n.addr}
}

// loggedIn returns r, with a Basic login of password.
func (r *registryClient) loggedIn(password string) *registryClient {
	in := *r
	in.password = password
	return &in
}

// answer is a registry's answer: its status, headers and body.
type answer struct {
	status int
	header http.Header
	body   []byte
}

// code returns the code of the first error a's body names.
func (a answer) code() string {
	var body struct {
		Errors []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	if json.Unmarshal(a.body, &body) != nil || len(body.Errors) == 0 {
		return ""
	}
	return body.Errors[0].Code
}

// try calls the registry: method at path, a path from the base or a
// Location the registry answered, with header and body.
func (r *registryClient) try(method, path string, header http.Header, body []byte) answer {
	r.t.Helper()
	req, err := http.NewRequestWithContext(r.t.Context(), method, r.base+path, bytes.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	if body == nil {
		req.Body, req.ContentLength = http.NoBody, 0
	}
	for k, vs := range header {
		req.Header[k] = vs
	}
	if r.password != "" {
		req.SetBasicAuth("anyone", r.password)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		r.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		r.t.Fatalf("%s %s: %v", method, path, err)
	}
	return answer{status: resp.StatusCode, header: resp.Header, body: got}
}

// call is try, failing the test unless the registry answers want.
func (r *registryClient) call(want int, method, path string, header http.Header, body []byte) answer {
	r.t.Helper()
	a := r.try(method, path, header, body)
	if a.status != want {
		r.t.Fatalf("%s %s = %d %s, want %d", method, path, a.status, a.body, want)
	}
	return a
}

// blob is the bytes of a blob, and its digest.
type blob struct {
	data   []byte
	digest string
}

func blobOf(data []byte) blob {
	sum := sha256.Sum256(data)
	return blob{data: data, digest: "sha256:" + hex.EncodeToString(sum[:])}
}

// pushChunked pushes b into repo in two chunks, each PATCHed with its
// Content-Range, which the registry takes only with a Content-Length that
// matches it, and a last PUT.
func (r *registryClient) pushChunked(repo string, b blob) {
	r.t.Helper()
	at := r.call(http.StatusAccepted, http.MethodPost, "/v2/"+repo+"/blobs/uploads/", nil, nil).header.Get("Location")
	half := len(b.data) / 2
	for _, chunk := range [][2]int{{0, half}, {half, len(b.data)}} {
		h := http.Header{
			"Content-Type":  {"application/octet-stream"},
			"Content-Range": {fmt.Sprintf("%d-%d", chunk[0], chunk[1]-1)},
		}
		at = r.call(http.StatusAccepted, http.MethodPatch, at, h, b.data[chunk[0]:chunk[1]]).header.Get("Location")
	}
	sep := "?"
	if strings.Contains(at, "?") {
		sep = "&"
	}
	r.call(http.StatusCreated, http.MethodPut, at+sep+"digest="+b.digest, nil, nil)
}

// pushWhole pushes b into repo in one call.
func (r *registryClient) pushWhole(repo string, b blob) {
	r.t.Helper()
	r.call(http.StatusCreated, http.MethodPost, "/v2/"+repo+"/blobs/uploads/?digest="+b.digest, http.Header{"Content-Type": {"application/octet-stream"}}, b.data)
}

// putManifest puts m, of mediaType, into repo, under ref, a tag or its
// digest.
func (r *registryClient) putManifest(repo, ref, mediaType string, m blob) {
	r.t.Helper()
	r.call(http.StatusCreated, http.MethodPut, "/v2/"+repo+"/manifests/"+ref, http.Header{"Content-Type": {mediaType}}, m.data)
}

// image is an image for one platform: its layer, configuration and
// manifest.
type image struct {
	layer, config, manifest blob
}

// imageFor returns an image for linux on arch, whose layer holds what.
func imageFor(t *testing.T, arch, what string) image {
	t.Helper()
	layer := blobOf([]byte(what))
	config := blobOf(fmt.Appendf(nil, `{"os":"linux","architecture":%q}`, arch))
	manifest, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     registry.OCIManifest,
		"config":        map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": config.digest, "size": len(config.data)},
		"layers":        []map[string]any{{"mediaType": "application/vnd.oci.image.layer.v1.tar", "digest": layer.digest, "size": len(layer.data)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return image{layer: layer, config: config, manifest: blobOf(manifest)}
}

// pushImage pushes img into repo, under tag, its layer in chunks.
func (r *registryClient) pushImage(repo, tag string, img image) {
	r.t.Helper()
	r.pushChunked(repo, img.layer)
	r.pushWhole(repo, img.config)
	r.putManifest(repo, tag, registry.OCIManifest, img.manifest)
}

// pushIndex pushes imgs into repo, each by its digest, and an index of
// them under tag, naming each one's platform, and returns the index.
func (r *registryClient) pushIndex(t *testing.T, repo, tag string, imgs map[string]image) blob {
	r.t.Helper()
	var entries []map[string]any
	for _, arch := range slices.Sorted(func(yield func(string) bool) {
		for arch := range imgs {
			if !yield(arch) {
				return
			}
		}
	}) {
		img := imgs[arch]
		r.pushChunked(repo, img.layer)
		r.pushWhole(repo, img.config)
		r.putManifest(repo, img.manifest.digest, registry.OCIManifest, img.manifest)
		entries = append(entries, map[string]any{
			"mediaType": registry.OCIManifest, "digest": img.manifest.digest, "size": len(img.manifest.data),
			"platform": map[string]string{"os": "linux", "architecture": arch},
		})
	}
	index, err := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": registry.OCIIndex, "manifests": entries})
	if err != nil {
		t.Fatal(err)
	}
	r.putManifest(repo, tag, registry.OCIIndex, blobOf(index))
	return blobOf(index)
}

// pulled fails the test unless r pulls img from repo, under tag: its
// manifest, and each of its blobs, byte for byte.
func (r *registryClient) pulled(repo, tag string, img image) {
	r.t.Helper()
	got := r.call(http.StatusOK, http.MethodGet, "/v2/"+repo+"/manifests/"+tag, http.Header{"Accept": {registry.OCIManifest}}, nil)
	if !bytes.Equal(got.body, img.manifest.data) {
		r.t.Errorf("the manifest of %s:%s through %s is %s, want %s", repo, tag, r.base, got.body, img.manifest.data)
	}
	for _, b := range []blob{img.config, img.layer} {
		if got := r.call(http.StatusOK, http.MethodGet, "/v2/"+repo+"/blobs/"+b.digest, nil, nil); !bytes.Equal(got.body, b.data) {
			r.t.Errorf("the blob %s through %s is %q, want %q", b.digest, r.base, got.body, b.data)
		}
	}
}

// The registry's Cluster folder gets a copy in charge on a leader-eligible
// node as the cluster starts, which the services of each leader-eligible
// node keep a copy of; no node runs a container of the registry's name.
func TestTheRegistryFolderGetsACopyInCharge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := registryCluster(t)
		r, ok := clusterFoldersRecord(t, a, records.RegistryName)
		if !ok || (r.Owner != a.Core.ID() && r.Owner != b.Core.ID()) {
			t.Fatalf("the registry's cluster-folders record is %+v (%v), want its copy in charge on a leader-eligible node", r, ok)
		}
		for _, n := range []*Node{a, b} {
			c.Eventually(func() bool {
				return slices.ContainsFunc(positionsHeard(a, n), func(p membership.MirrorPosition) bool {
					return p.Container == records.RegistryName && p.Folder == records.RegistryFolder
				})
			}, n.Name+"'s services keep no copy of the registry's folder")
		}
		if got := assignedTo(t, a, records.RegistryName); got != nil {
			t.Errorf("the registry is assigned to %v, want it never placed as a container", got)
		}
		for _, n := range []*Node{a, b, w} {
			if u := n.engine.Unit(records.RegistryName); u != (workload.UnitState{}) {
				t.Errorf("%s runs the unit %+v of the registry's name, want none", n.Name, u)
			}
		}
	})
}

// An image pushed through any node's port, a worker's too, in chunks, is
// pulled, byte for byte, through each leader-eligible node's loopback
// port: through the copy in charge's own, and through another's, which
// sends the pull on to it.
func TestPushesReachTheRegistryFromAnyNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := registryCluster(t)
		img := imageFor(t, "arm64", "the layer's bytes, pushed through the worker")
		c.pushesAt(t, w, browserAddr).pushImage("team/app", "1.0", img)
		for _, n := range []*Node{a, b} {
			pullsAt(t, n).pulled("team/app", "1.0", img)
		}
	})
}

// With an admin password set, a push or a pull through a node's port needs
// it, in a Basic login under any user name: with none, or a wrong one, it
// is answered 401, with the Basic challenge, whatever origin the caller
// names, at the copy in charge's node, which checks it itself, as at
// another, which sends it on to be checked. The loopback port's pulls need
// none.
func TestTheRegistryAsksForTheAdminPassword(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, _, w := registryCluster(t)
		passwordSet(t, a)
		public := c.pushesAt(t, w, browserAddr)
		unauthorized := func(what string, got answer) {
			t.Helper()
			if got.status != http.StatusUnauthorized || got.header.Get("WWW-Authenticate") != `Basic realm="Homestead"` || got.code() != ociregistry.CodeUnauthorized {
				t.Errorf("%s = %d %s, WWW-Authenticate %q; want 401 UNAUTHORIZED, asking for a Basic login", what, got.status, got.body, got.header.Get("WWW-Authenticate"))
			}
		}
		if !chargeOn(t, a, records.RegistryName, a)() {
			t.Fatalf("the registry's copy in charge isn't %s's", a.Name)
		}
		loopback := http.Header{daemon.RegistryOriginHeader: {"loopback"}}
		for _, n := range []*Node{a, w} {
			at := c.pushesAt(t, n, browserAddr)
			unauthorized("a push with no login through "+n.Name, at.try(http.MethodPost, "/v2/team/app/blobs/uploads/", nil, nil))
			unauthorized("a push with no login through "+n.Name+", naming the loopback origin", at.try(http.MethodPost, "/v2/team/app/blobs/uploads/", loopback, nil))
		}

		img := imageFor(t, "arm64", "pushed with the admin password")
		public.loggedIn(password).pushImage("team/app", "1.0", img)
		unauthorized("a push with a wrong password", c.pushesAt(t, w, otherAddr).loggedIn("not the password").try(http.MethodPost, "/v2/team/app/blobs/uploads/", nil, nil))
		unauthorized("a pull with no login", public.try(http.MethodGet, "/v2/team/app/manifests/1.0", nil, nil))
		pullsAt(t, a).pulled("team/app", "1.0", img)
	})
}

// A node's call of the registry, which the node in charge takes behind the
// peer checks, does what its origin allows, whatever node it comes from: a
// loopback one pulls alone, 405 UNSUPPORTED otherwise; and a node's own
// changes the images from a node that holds the store alone, 403 DENIED
// otherwise. So a worker's certificate can't push or delete an image that
// every node runs. One that names no origin, or a public one that names no
// caller, is refused, 500 UNKNOWN.
func TestANodesCallsOfTheRegistryAreChecked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := registryCluster(t)
		img := imageFor(t, "arm64", "pushed before the nodes' calls")
		c.pushesAt(t, a, browserAddr).pushImage("team/app", "1.0", img)
		if !chargeOn(t, a, records.RegistryName, a)() {
			t.Fatalf("the registry's copy in charge isn't %s's", a.Name)
		}
		origin := func(o string) http.Header { return http.Header{daemon.RegistryOriginHeader: {o}} }
		const manifest = "/v2/team/app/manifests/1.0"

		fromWorker := c.nodeCallsAt(t, w, a)
		for _, tc := range []struct {
			origin string
			status int
			code   string
		}{
			{"loopback", http.StatusMethodNotAllowed, ociregistry.CodeUnsupported},
			{"daemon", http.StatusForbidden, ociregistry.CodeDenied},
		} {
			for _, call := range []struct{ method, path string }{
				{http.MethodPost, "/v2/team/app/blobs/uploads/"},
				{http.MethodPut, manifest},
				{http.MethodDelete, manifest},
			} {
				if got := fromWorker.try(call.method, call.path, origin(tc.origin), nil); got.status != tc.status || got.code() != tc.code {
					t.Errorf("a worker's %s %s naming the %s origin = %d %s, want %d %s", call.method, call.path, tc.origin, got.status, got.body, tc.status, tc.code)
				}
			}
		}
		fromWorker.call(http.StatusOK, http.MethodGet, manifest, origin("loopback"), nil)
		for what, header := range map[string]http.Header{
			"names no origin":             nil,
			"is public, naming no caller": origin("public"),
			"names an origin of no kind":  origin("anywhere"),
		} {
			if got := fromWorker.try(http.MethodGet, manifest, header, nil); got.status != http.StatusInternalServerError || got.code() != ociregistry.CodeUnknown {
				t.Errorf("a node's call that %s = %d %s, want 500 UNKNOWN", what, got.status, got.body)
			}
		}
		pullsAt(t, a).pulled("team/app", "1.0", img)

		c.nodeCallsAt(t, b, a).call(http.StatusAccepted, http.MethodDelete, manifest, origin("daemon"), nil)
		pullsAt(t, a).call(http.StatusNotFound, http.MethodGet, manifest, nil, nil)
	})
}

// nodeCallsAt is a client of the registry at n's port, as from's daemon
// calls it there, under the services' prefix, over the node client,
// presenting from's certificate.
func (c *Cluster) nodeCallsAt(t *testing.T, from, n *Node) *registryClient {
	t.Helper()
	client := c.nodeClient(t, from.addr, nodeCertificate(t, from), n)
	client.Transport = toPeer{node: n.Core.ID(), next: client.Transport}
	return &registryClient{t: t, client: client, base: "https://" + n.addr + "/services"}
}

// toPeer is a RoundTripper that makes each call, through next, a call
// meant for node, as a node client's call must name one
// (transport.WithPeer).
type toPeer struct {
	node uuid.UUID
	next http.RoundTripper
}

func (p toPeer) RoundTrip(req *http.Request) (*http.Response, error) {
	return p.next.RoundTrip(req.WithContext(transport.WithPeer(req.Context(), p.node)))
}

// CloseIdleConnections closes next's idle connections, as the node
// client's do when its test ends.
func (p toPeer) CloseIdleConnections() {
	p.next.(interface{ CloseIdleConnections() }).CloseIdleConnections()
}

// The loopback port takes pulls alone: a push there is refused, 405
// UNSUPPORTED.
func TestLoopbackRefusesPushes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, a, _, _ := registryCluster(t)
		got := pullsAt(t, a).try(http.MethodPost, "/v2/team/app/blobs/uploads/", nil, nil)
		if got.status != http.StatusMethodNotAllowed || got.code() != ociregistry.CodeUnsupported {
			t.Errorf("a push through the loopback port = %d %s, want 405 UNSUPPORTED", got.status, got.body)
		}
	})
}

// The registry's copy in charge, on a node that leaves, moves to the other
// leader-eligible node's copy, as a container's Cluster folder's does,
// before the node is removed: what was pushed before is pulled after.
func TestAPlannedRemoveMovesTheRegistrysCharge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, b, w := registryCluster(t)
		img := imageFor(t, "arm64", "pushed before the copy in charge left")
		c.pushesAt(t, w, browserAddr).pushImage("team/app", "1.0", img)
		if !chargeOn(t, a, records.RegistryName, a)() {
			t.Fatalf("the registry's copy in charge isn't %s's, which the test removes", a.Name)
		}
		c.waitLevel(t, a, records.RegistryName, records.RegistryFolder, a, b)
		if forced, err := c.leaveWaiting(t, a); err != nil || forced {
			t.Fatalf("leaving = forced %v, %v; want the cluster to record the removal, and no error", forced, err)
		}
		if err := c.stoppedOnItsOwn(a); !errors.Is(err, daemon.ErrNodeRemoved) {
			t.Fatalf("the node that left stopped with %v, want daemon.ErrNodeRemoved", err)
		}
		if r, _ := clusterFoldersRecord(t, b, records.RegistryName); r.Owner != b.Core.ID() || r.Previous != a.Core.ID() {
			t.Fatalf("the registry's cluster-folders record is %+v, want its charge moved to %s, off %s", r, b.Name, a.Name)
		}
		c.Eventually(func() bool {
			return pullsAt(t, b).try(http.MethodGet, "/v2/", nil, nil).status == http.StatusOK
		}, "the registry does not answer through "+b.Name+"'s loopback port")
		pullsAt(t, b).pulled("team/app", "1.0", img)
		c.pushesAt(t, w, browserAddr).pulled("team/app", "1.0", img)
	})
}

// The leader reads the platforms of a container's image in the cluster's
// registry through its loopback port: one not pushed yet is an error, and
// the container waits, unplaced; once an index of it for arm64 and amd64
// is pushed, the next read finds both, and the container is placed.
func TestTheLeaderReadsClusterImagesPlatforms(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, _, w := registryCluster(t)
		writeWorkload(t, a, "app", []byte("[Homestead]\nCopies=1\n\n[Container]\nImage="+registry.ClusterHost+"/team/app:1.0\n"))
		c.Eventually(func() bool { return platformsError(t, a, "app") != "" }, "the leader records no error reading app's platforms")
		if got := assignedTo(t, a, "app"); len(got) != 0 {
			t.Fatalf("app, whose image isn't pushed, is placed on %v", got)
		}

		c.pushesAt(t, w, browserAddr).pushIndex(t, "team/app", "1.0", map[string]image{
			"arm64": imageFor(t, "arm64", "the arm64 layer"),
			"amd64": imageFor(t, "amd64", "the amd64 layer"),
		})
		c.Advance(platformsRetry)
		c.Eventually(func() bool { return len(assignedTo(t, a, "app")) == 1 }, "the leader does not place app once its image is pushed")
		if got := platformsError(t, a, "app"); got != "" {
			t.Errorf("app's platforms error is %q once its image is pushed, want none", got)
		}
	})
}

// The Images tab's calls, through a worker's API, which sends them on to
// the leader, read what was pushed: each tag, with the digest of its
// manifest or index and the size of its image or images, the registry's
// size in all, which counts an image two tags share once, and the
// leader's address to push to. Remove deletes a tag.
func TestTheAPIListsAndRemovesTheRegistrysImages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, a, _, w := registryCluster(t)
		pushes := c.pushesAt(t, w, browserAddr)
		one := imageFor(t, "arm64", "the layer of 1.0, and of 2.0 for arm64")
		amd64 := imageFor(t, "amd64", "the layer of 2.0 for amd64")
		pushes.pushImage("team/app", "1.0", one)
		two := pushes.pushIndex(t, "team/app", "2.0", map[string]image{"arm64": one, "amd64": amd64})
		size := func(imgs ...image) uint64 {
			var n int
			for _, img := range imgs {
				n += len(img.config.data) + len(img.layer.data)
			}
			return uint64(n)
		}
		public := c.publicAPI(t, browserAddr, w)
		listed := func(what string, want []*pb.Image, total uint64) {
			t.Helper()
			resp, err := public.images.List(t.Context(), &pb.ImagesServiceListRequest{})
			if err != nil {
				t.Fatalf("List %s: %v", what, err)
			}
			for _, i := range resp.GetImages() {
				if i.GetPushedAt() == nil {
					t.Errorf("List %s doesn't say when %s was pushed", what, i.GetTag())
				}
				i.PushedAt = nil // the file system's clock, not the test's
			}
			if !slices.EqualFunc(resp.GetImages(), want, func(a, b *pb.Image) bool { return proto.Equal(a, b) }) {
				t.Errorf("List %s lists %v, want %v", what, resp.GetImages(), want)
			}
			if resp.GetTotalBytes() != total {
				t.Errorf("List %s says %d bytes in all, want %d", what, resp.GetTotalBytes(), total)
			}
			if want := net.JoinHostPort(a.hostname+".local", fmt.Sprint(transport.DefaultPort)); resp.GetPushAddress() != want {
				t.Errorf("List %s says to push to %q, want the leader's %q", what, resp.GetPushAddress(), want)
			}
		}
		twoImage := &pb.Image{Repository: "team/app", Tag: "2.0", Digest: two.digest, SizeBytes: size(one, amd64)}
		listed("of two tags", []*pb.Image{twoImage, {Repository: "team/app", Tag: "1.0", Digest: one.manifest.digest, SizeBytes: size(one)}}, size(one, amd64))

		if _, err := public.images.Remove(t.Context(), &pb.ImagesServiceRemoveRequest{Repository: "team/app", Tag: "1.0"}); err != nil {
			t.Fatalf("Remove = %v", err)
		}
		listed("once 1.0 is removed", []*pb.Image{twoImage}, size(one, amd64))
	})
}

// platformsRetry is how long after a failed read the leader reads an
// image's platforms again (daemon's platformsRetry), and a round more.
const platformsRetry = 10*time.Minute + oneRound

// platformsError returns the error of the last read of the platforms of
// the container name's image, as n's assignment record of it holds it: ""
// for none, or no record.
func platformsError(t *testing.T, n *Node, name string) string {
	t.Helper()
	all, err := records.Assignments(n.Core.Store())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(all, func(a records.Assignment) bool { return a.Name == name })
	if i < 0 {
		return ""
	}
	return all[i].Rec.GetPlatformsError()
}
