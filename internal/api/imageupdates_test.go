package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
)

// imagesFake is the images of the registries, and of the nodes: an
// ImageReader, and what the nodes answer. Its maps are by a canonical
// reference, or by a node.
type imagesFake struct {
	mu        sync.Mutex
	tags      map[string]string                 // the digest each tag names
	down      map[string]error                  // why a read of a reference fails
	versions  map[string]string                 // the version an image is labelled with
	platforms map[string]int                    // how many platforms an image is for; none: the registry doesn't have it
	reads     []string                          // the reads made, as "what reference"
	copies    map[uuid.UUID]map[string][]string // the digests of each container's image
	away      map[uuid.UUID]error               // why a node doesn't answer
	pulls     []string                          // the downloads begun, as "node reference"
	// download is what a download does; it works at once if nil.
	download func(ctx context.Context, node uuid.UUID) error
}

func newImagesFake() *imagesFake {
	return &imagesFake{tags: map[string]string{}, down: map[string]error{}, versions: map[string]string{}, platforms: map[string]int{}, copies: map[uuid.UUID]map[string][]string{}, away: map[uuid.UUID]error{}}
}

// read notes the read of what of image, and returns the image's canonical
// reference, or why the read fails.
func (f *imagesFake) read(what, image string) (string, error) {
	ref, err := registry.Canonical(image)
	if err != nil {
		return "", err
	}
	f.reads = append(f.reads, what+" "+ref)
	return ref, f.down[ref]
}

func (f *imagesFake) Digest(_ context.Context, image string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ref, err := f.read("digest", image)
	if err != nil {
		return "", err
	}
	if f.tags[ref] == "" {
		return "", fmt.Errorf("%s: %w", image, registry.ErrNotFound)
	}
	return f.tags[ref], nil
}

func (f *imagesFake) Version(_ context.Context, image string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ref, err := f.read("version", image)
	return f.versions[ref], err
}

func (f *imagesFake) Platforms(_ context.Context, image string) ([]registry.Platform, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ref, err := f.read("platforms", image)
	if err != nil {
		return nil, err
	}
	n, ok := f.platforms[ref]
	if !ok {
		return nil, fmt.Errorf("%s: %w", image, registry.ErrNotFound)
	}
	return make([]registry.Platform, n), nil
}

func (f *imagesFake) digestsOn(_ context.Context, node uuid.UUID) (map[string][]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.copies[node]), f.away[node]
}

func (f *imagesFake) pull(ctx context.Context, node uuid.UUID, image string) error {
	f.mu.Lock()
	f.pulls = append(f.pulls, node.String()+" "+image)
	download := f.download
	f.mu.Unlock()
	if download == nil {
		return nil
	}
	return download(ctx, node)
}

func (f *imagesFake) pullsMade() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(slices.Values(f.pulls))
}

// errNotLeading and errNoneLeads are the errors of a write on a node that
// doesn't lead.
var errNotLeading, errNoneLeads = errors.New("this node does not lead"), errors.New("no node leads")

// sha is a digest, made of c.
func sha(c string) string { return "sha256:" + strings.Repeat(c, 64) }

const (
	appImage = "registry.example.com/team/app"
	appFile  = "[Container]\nImage=" + appImage + ":latest\n"
)

// updatesFixture is a cluster of three nodes, node-a, which leads, node-b, and
// node-c, which is away, that runs app1 on all three: node-a and node-b by the
// digests old, one of their platform's image, and one of its index; the tag
// names new.
type updatesFixture struct {
	t      *testing.T
	n      *fakeNode
	s      workloadsService
	images imagesService
	f      *imagesFake
	b, c   uuid.UUID
}

func newUpdatesFixture(t *testing.T) *updatesFixture {
	t.Helper()
	n := newFakeNode(t)
	u := &updatesFixture{t: t, n: n, s: n.service(t), f: n.images, b: uuid.New(), c: uuid.New()}
	u.images = imagesService{node: n, updates: n.updates}
	n.addNode(t, n.id, "node-a", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, u.b, "node-b", pb.NodeState_NODE_STATE_APPROVED)
	n.addNode(t, u.c, "node-c", pb.NodeState_NODE_STATE_APPROVED)
	n.hear(u.b, membership.Report{})
	create(t, u.s, "app1", appFile)
	n.assign(t, "app1", assigned(n.id, u.b, u.c))
	u.f.tags[appImage+":latest"] = sha("2")
	u.f.platforms[appImage+"@"+sha("a")] = 1
	u.f.platforms[appImage+"@"+sha("1")] = 3
	u.runs("app1", sha("a"), sha("1"))
	return u
}

// runs has node-a and node-b run the container name by digests.
func (u *updatesFixture) runs(name string, digests ...string) {
	for _, node := range []uuid.UUID{u.n.id, u.b} {
		u.runsOn(node, name, digests...)
	}
}

func (u *updatesFixture) runsOn(node uuid.UUID, name string, digests ...string) {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	if u.f.copies[node] == nil {
		u.f.copies[node] = map[string][]string{}
	}
	u.f.copies[node][name] = digests
}

func (u *updatesFixture) update(name string) (string, error) {
	resp, err := u.s.UpdateImage(u.t.Context(), &pb.WorkloadsServiceUpdateImageRequest{Name: name})
	return resp.GetImage(), err
}

func (u *updatesFixture) goBack(name string) (string, error) {
	resp, err := u.s.GoBack(u.t.Context(), &pb.WorkloadsServiceGoBackRequest{Name: name})
	return resp.GetImage(), err
}

// began fails the test unless a change began, to app's image at digest.
func (u *updatesFixture) began(image string, err error, digest string) {
	u.t.Helper()
	if err != nil {
		u.t.Fatal(err)
	}
	if want := appImage + "@" + digest; image != want {
		u.t.Errorf("the change is to %s, want %s", image, want)
	}
}

func (u *updatesFixture) shown(name string) *pb.Workload {
	u.t.Helper()
	for _, w := range list(u.t, u.s).GetWorkloads() {
		if w.GetName() == name {
			return w
		}
	}
	u.t.Fatalf("no container called %s", name)
	return nil
}

func (u *updatesFixture) record(name string) records.Workload {
	u.t.Helper()
	w, ok, err := records.WorkloadNamed(u.n.st, name)
	if err != nil || !ok {
		u.t.Fatalf("the record of %s: %v, %v", name, ok, err)
	}
	return w
}

// wantImage checks that app1 runs image, and can go back to previous, of
// app's repository, by their digests; "" is none.
func (u *updatesFixture) wantImage(digest, previous string) {
	u.t.Helper()
	at := func(digest string) string {
		if digest == "" {
			return ""
		}
		return appImage + "@" + digest
	}
	w := u.shown("app1")
	if w.GetRunningImage() != at(digest) || w.GetCanGoBack() != (previous != "") {
		u.t.Errorf("app1 runs %q, and can go back: %v; want %q, %v", w.GetRunningImage(), w.GetCanGoBack(), at(digest), previous != "")
	}
	if got := u.record("app1").PreviousImage(); got != at(previous) {
		u.t.Errorf("app1 can go back to %q, want %q", got, at(previous))
	}
}

// wantFailed checks that the last change of app1 failed, for reason, and
// that no pin was written.
func (u *updatesFixture) wantFailed(reason string) {
	u.t.Helper()
	c := u.shown("app1").GetImageChange()
	if c.GetState() != pb.ImageChange_STATE_FAILED || c.GetError() != reason {
		u.t.Errorf("the change of app1 is %v, want it failed: %s", c, reason)
	}
	u.wantImage("", "")
}

// held has every download wait, and returns begun, which is sent a node as
// its download begins, and finish, which ends one with an error, or nil.
func (u *updatesFixture) held() (begun <-chan uuid.UUID, finish chan<- error) {
	b, f := make(chan uuid.UUID, 8), make(chan error)
	u.f.download = func(ctx context.Context, node uuid.UUID) error {
		b <- node
		select {
		case err := <-f:
			return err
		case <-ctx.Done():
			return connect.NewError(connect.CodeUnavailable, "the download was stopped").WithCause(ctx.Err())
		}
	}
	return b, f
}

// An update has each connected node download the image, while the container
// runs the old one, and pins it once both have it: to the digest the tag
// names, with the index's digest of the one before to go back to. The node
// that is away isn't asked, a second change is refused meanwhile, the
// caller's end stops nothing, and neither the file nor the version changes.
func TestUpdateImage(t *testing.T) {
	u := newUpdatesFixture(t)
	before := u.shown("app1")
	if before.GetRunningImage() != "" || before.GetCanGoBack() || before.GetImageChange() != nil {
		t.Errorf("before any update, app1 = %v", before)
	}
	begun, finish := u.held()
	ctx, cancel := context.WithCancel(t.Context())
	resp, err := u.s.UpdateImage(ctx, &pb.WorkloadsServiceUpdateImageRequest{Name: "app1"})
	u.began(resp.GetImage(), err, sha("2"))
	cancel()
	<-begun
	<-begun

	if got := u.shown("app1").GetImageChange(); got.GetState() != pb.ImageChange_STATE_DOWNLOADING || got.GetError() != "" {
		t.Errorf("the change under way is %v, want DOWNLOADING", got)
	}
	_, err = u.update("app1")
	wantCode(t, "a second UpdateImage", err, connect.CodeFailedPrecondition, "updating")
	_, err = u.goBack("app1")
	wantCode(t, "GoBack during an update", err, connect.CodeFailedPrecondition, "updating")
	finish <- nil
	u.wantImage("", "") // one node has the image, and the other doesn't
	finish <- nil
	u.n.work.Wait()

	u.wantImage(sha("2"), sha("1"))
	after := u.shown("app1")
	if after.GetImageChange() != nil {
		t.Errorf("once updated, the change is %v, want none", after.GetImageChange())
	}
	if after.GetFile() != before.GetFile() || after.GetVersion() != before.GetVersion() {
		t.Errorf("the update changed the file, or its version: %v, was %v", after, before)
	}
	image := " " + appImage + "@" + sha("2")
	want := slices.Sorted(slices.Values([]string{u.n.id.String() + image, u.b.String() + image}))
	if got := u.f.pullsMade(); !slices.Equal(got, want) {
		t.Errorf("the downloads = %q, want %q", got, want)
	}
}

// The image that an update under way downloads is no old image, for ListOld
// and RemoveOld both, until its pin is written, which keeps it, or it fails.
func TestAnImageBeingDownloadedIsNotOld(t *testing.T) {
	u := newUpdatesFixture(t)
	reg := newRegistryFake()
	u.images.registry = reg.client()
	var kept []string
	u.images.oldImages = func(_ context.Context, node uuid.UUID, keep []string) ([]*pb.OldImage, error) {
		if node == u.n.id {
			kept = keep
		}
		return nil, nil
	}
	u.images.removeOldImages = func(_ context.Context, _ uuid.UUID, keep, _ []string) ([]string, error) {
		kept = keep
		return nil, nil
	}
	check := func(want ...string) {
		t.Helper()
		if _, err := u.images.ListOld(t.Context(), &pb.ImagesServiceListOldRequest{}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(kept, want) {
			t.Errorf("ListOld has a node keep %q, want %q", kept, want)
		}
		kept = nil
		if _, err := u.images.RemoveOld(t.Context(), &pb.ImagesServiceRemoveOldRequest{NodeId: u.b.String(), Ids: []string{"a"}}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(kept, want) {
			t.Errorf("RemoveOld has a node keep %q, want %q", kept, want)
		}
	}
	tag, image := appImage+":latest", appImage+"@"+sha("2")
	check(tag)
	begun, finish := u.held()
	if _, err := u.update("app1"); err != nil {
		t.Fatal(err)
	}
	<-begun
	<-begun
	check(tag, image)
	finish <- errors.New("no space left")
	u.n.work.Wait()
	check(tag)
}

// UpdateImage and GoBack say why they change nothing, by the registry's or
// the node's own words.
func TestUpdateImageRefusals(t *testing.T) {
	u := newUpdatesFixture(t)
	create(t, u.s, "fixed", "[Container]\nImage="+appImage+"@"+sha("1")+"\n")
	create(t, u.s, "gone", "[Container]\nImage="+appImage+":gone\n")
	refused := func(name string, code connect.Code, message string) {
		t.Helper()
		_, err := u.update(name)
		wantCode(t, "UpdateImage of "+name, err, code, message)
	}
	refused("nosuch", connect.CodeNotFound, "no container is called nosuch")
	refused("fixed", connect.CodeFailedPrecondition, "its file names a digest")
	refused("gone", connect.CodeUnavailable, "the registry has no such image")
	_, err := u.goBack("nosuch")
	wantCode(t, "GoBack of no container", err, connect.CodeNotFound, "no container is called nosuch")
	_, err = u.goBack("app1")
	wantCode(t, "GoBack of a container never updated", err, connect.CodeFailedPrecondition, "nothing to go back to")

	u.f.away[u.b] = connect.NewError(connect.CodeAborted, "podman failed")
	refused("app1", connect.CodeUnavailable, "node-b: podman failed")
	delete(u.f.away, u.b)
	u.f.down[appImage+"@"+sha("1")] = errors.New("registry.example.com answered 503")
	refused("app1", connect.CodeUnavailable, "registry.example.com answered 503")
	delete(u.f.down, appImage+"@"+sha("1"))

	u.runs("app1", sha("b"), sha("2"))
	refused("app1", connect.CodeFailedPrecondition, "up to date")
	u.runsOn(u.b, "app1", sha("a"), sha("1"))
	image, err := u.update("app1") // one copy is behind
	u.began(image, err, sha("2"))
	u.n.work.Wait()
	u.wantImage(sha("2"), sha("1"))
	refused("app1", connect.CodeFailedPrecondition, "up to date")

	u.n.lose()
	refused("app1", connect.CodeFailedPrecondition, "up to date")
	u.f.tags[appImage+":latest"] = sha("3")
	if _, err := u.update("app1"); !errors.Is(err, errNotLeading) {
		t.Errorf("UpdateImage on a node that doesn't lead = %v", err)
	}
	if n := len(u.n.updates.underWay); n > 0 {
		t.Errorf("%d updates are under way once each was refused", n)
	}
}

// A container's image before its first update is the one a node pulled, by
// the first digest it gives, if the registry has it no more; and there is none
// to go back to when no node runs it.
func TestTheImageBeforeTheFirstUpdate(t *testing.T) {
	u := newUpdatesFixture(t)
	clear(u.f.platforms)
	image, err := u.update("app1")
	u.began(image, err, sha("2"))
	u.n.work.Wait()
	u.wantImage(sha("2"), sha("a"))

	u = newUpdatesFixture(t)
	if _, err := u.s.Stop(t.Context(), &pb.WorkloadsServiceStopRequest{Name: "app1"}); err != nil {
		t.Fatal(err)
	}
	clear(u.f.copies)
	image, err = u.update("app1")
	u.began(image, err, sha("2"))
	u.n.work.Wait()
	u.wantImage(sha("2"), "")
	if !u.shown("app1").GetStopped() {
		t.Error("an update started a stopped container")
	}
}

// A download that fails on one of two nodes ends the other's, pins nothing,
// and says why, naming the node, until a change works.
func TestAFailedDownloadChangesNothing(t *testing.T) {
	u := newUpdatesFixture(t)
	other := make(chan struct{})
	u.f.download = func(ctx context.Context, node uuid.UUID) error {
		if node == u.b {
			return connect.NewError(connect.CodeAborted, "no space left")
		}
		<-ctx.Done()
		close(other)
		return ctx.Err()
	}
	image, err := u.update("app1")
	u.began(image, err, sha("2"))
	u.n.work.Wait()
	<-other
	u.wantFailed("node-b: no space left")

	u.f.download = nil
	if _, err := u.update("app1"); err != nil {
		t.Fatal(err)
	}
	u.n.work.Wait()
	u.wantImage(sha("2"), sha("1"))
	if c := u.shown("app1").GetImageChange(); c != nil {
		t.Errorf("once an update works, the change is %v, want none", c)
	}
}

// What is done to a container while its image downloads holds: a file of
// another image is pinned to nothing, any other edit stays beside the pin, and
// a container removed, or made anew, isn't changed.
func TestAChangeDuringAnUpdate(t *testing.T) {
	during := func(t *testing.T, do func(u *updatesFixture)) *updatesFixture {
		u := newUpdatesFixture(t)
		begun, finish := u.held()
		if _, err := u.update("app1"); err != nil {
			t.Fatal(err)
		}
		<-begun
		<-begun
		do(u)
		finish <- nil
		finish <- nil
		u.n.work.Wait()
		return u
	}
	edit := func(u *updatesFixture, file string) {
		t.Helper()
		if _, err := u.s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "app1", Version: u.record("app1").Version(), Source: fileSource(file)}); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(u *updatesFixture) {
		t.Helper()
		if _, err := (workloadsService{node: u.n}).Remove(t.Context(), &pb.WorkloadsServiceRemoveRequest{Name: "app1"}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("another image", func(t *testing.T) {
		u := during(t, func(u *updatesFixture) { edit(u, "[Container]\nImage="+appImage+":other\n") })
		u.wantFailed("its file names another image")
	})
	t.Run("another edit", func(t *testing.T) {
		edited := appFile + "Environment=GREETING=hello\n"
		u := during(t, func(u *updatesFixture) { edit(u, edited) })
		u.wantImage(sha("2"), sha("1"))
		if got := u.shown("app1").GetFile(); got != edited {
			t.Errorf("the file is %q, want the edit's", got)
		}
	})
	t.Run("made anew", func(t *testing.T) {
		u := during(t, func(u *updatesFixture) {
			remove(u)
			u.n.clk.Advance(1)
			create(t, u.s, "app1", appFile)
		})
		u.wantImage("", "")
		if c := u.shown("app1").GetImageChange(); c != nil {
			t.Errorf("the new container shows the old one's change, %v", c)
		}
	})
	t.Run("removed", func(t *testing.T) {
		u := during(t, remove)
		if ws := list(t, u.s).GetWorkloads(); len(ws) > 0 {
			t.Errorf("the containers = %v, want none", ws)
		}
	})
	t.Run("moved", func(t *testing.T) {
		u := newUpdatesFixture(t)
		begun, finish := u.held()
		if _, err := u.update("app1"); err != nil {
			t.Fatal(err)
		}
		<-begun
		<-begun
		u.n.hear(u.c, membership.Report{})
		finish <- nil
		finish <- nil
		if node := <-begun; node != u.c {
			t.Errorf("%s downloads the image next, want the node that came back", node)
		}
		u.wantImage("", "")
		finish <- nil
		u.n.work.Wait()
		u.wantImage(sha("2"), sha("1"))
	})
}

// GoBack swaps the image a container runs for the one before, by the same
// steps, twice back to where it began; and a check then finds an update again.
func TestGoBack(t *testing.T) {
	u := newUpdatesFixture(t)
	if _, err := u.update("app1"); err != nil {
		t.Fatal(err)
	}
	u.n.work.Wait()
	u.runs("app1", sha("b"), sha("2"))
	u.wantCheck("app1", pb.ImageCheck_STATE_CURRENT, "")

	image, err := u.goBack("app1")
	u.began(image, err, sha("1"))
	u.n.work.Wait()
	u.wantImage(sha("1"), sha("2"))
	u.wantCheck("app1", pb.ImageCheck_STATE_UPDATE_AVAILABLE, "")
	image, err = u.goBack("app1")
	u.began(image, err, sha("2"))
	u.n.work.Wait()
	u.wantImage(sha("2"), sha("1"))
}

// An update ends as its node stops leading, and changes nothing: what the
// node knew of it, it no longer shows.
func TestLosingTheLeadStopsAnUpdate(t *testing.T) {
	u := newUpdatesFixture(t)
	begun, _ := u.held()
	if _, err := u.update("app1"); err != nil {
		t.Fatal(err)
	}
	<-begun
	<-begun
	u.n.lose()
	u.n.work.Wait()
	u.wantImage("", "")
	if c := u.shown("app1").GetImageChange(); c != nil {
		t.Errorf("a node that doesn't lead shows the change %v", c)
	}
	if n := len(u.n.updates.failed) + len(u.n.updates.underWay); n > 0 {
		t.Errorf("%d updates failed, or are under way, want none", n)
	}
}

// checked runs a check, and returns what it found of the container name.
func (u *updatesFixture) checked(name string) *pb.ImageCheck {
	u.t.Helper()
	resp, err := u.images.Check(u.t.Context(), &pb.ImagesServiceCheckRequest{})
	if err != nil {
		u.t.Fatal(err)
	}
	if !slices.IsSortedFunc(resp.GetChecks(), func(a, b *pb.ImageCheck) int { return cmp.Compare(a.GetContainer(), b.GetContainer()) }) {
		u.t.Errorf("the checks aren't sorted by container: %v", resp.GetChecks())
	}
	for _, c := range resp.GetChecks() {
		if c.GetContainer() == name {
			return c
		}
	}
	u.t.Fatalf("Check says nothing of %s", name)
	return nil
}

func (u *updatesFixture) wantCheck(name string, state pb.ImageCheck_State, reason string) {
	u.t.Helper()
	c := u.checked(name)
	if c.GetState() != state || c.GetError() != reason {
		u.t.Errorf("the check of %s = %v %q, want %v %q", name, c.GetState(), c.GetError(), state, reason)
	}
}

// A check says of each container whether every copy that answered runs the
// image its tag names now, or why it can't tell; one registry or node that
// fails leaves the others checked. An image that several containers use, however
// written, is asked for once.
func TestCheck(t *testing.T) {
	u := newUpdatesFixture(t)
	u.runs("app1", sha("b"), sha("2"))
	add := func(name, image string, nodes ...uuid.UUID) {
		create(t, u.s, name, "[Container]\nImage="+image+"\n")
		u.n.assign(t, name, assigned(nodes...))
	}
	const nginx = "registry-1.docker.io/library/nginx"
	u.f.tags[nginx+":latest"] = sha("5")
	u.f.versions[nginx+"@"+sha("4")], u.f.versions[nginx+"@"+sha("5")] = "1.0", "1.1"
	add("behind", "docker.io/nginx", u.n.id, u.b)
	u.runsOn(u.n.id, "behind", sha("5"))
	u.runsOn(u.b, "behind", sha("4"))
	add("behind2", "docker.io/library/nginx:latest", u.b)
	u.runsOn(u.b, "behind2", sha("4"))
	add("fixed", appImage+"@"+sha("1"), u.n.id)
	u.f.down["down.example.com/app:latest"] = errors.New("down.example.com: no answer")
	add("down", "down.example.com/app", u.n.id)
	add("built", appImage+":latest", u.n.id)
	u.runsOn(u.n.id, "built")
	add("nowhere", appImage+":latest", u.c)
	add("waiting", appImage+":latest", u.n.id)

	for name, want := range map[string]struct {
		state  pb.ImageCheck_State
		reason string
	}{
		"app1":    {pb.ImageCheck_STATE_CURRENT, ""},
		"behind":  {pb.ImageCheck_STATE_UPDATE_AVAILABLE, ""},
		"behind2": {pb.ImageCheck_STATE_UPDATE_AVAILABLE, ""},
		"fixed":   {pb.ImageCheck_STATE_FIXED, ""},
		"down":    {pb.ImageCheck_STATE_UNKNOWN, "down.example.com: no answer"},
		"built":   {pb.ImageCheck_STATE_UNKNOWN, "node-a: its image has no digest"},
		"nowhere": {pb.ImageCheck_STATE_UNKNOWN, "not running on a connected node"},
		"waiting": {pb.ImageCheck_STATE_UNKNOWN, "not running on a connected node"},
	} {
		u.wantCheck(name, want.state, want.reason)
	}

	u.f.reads = nil
	c := u.checked("behind")
	if c.GetVersion() != "1.0" || c.GetNewVersion() != "1.1" || c.GetImage() != "docker.io/nginx" || !c.GetCheckedAt().AsTime().Equal(start) {
		t.Errorf("the check of behind = %v, want it from 1.0 to 1.1, now", c)
	}
	slices.Sort(u.f.reads)
	if want := []string{
		"digest down.example.com/app:latest", "digest " + nginx + ":latest", "digest " + appImage + ":latest",
		"version " + nginx + "@" + sha("4"), "version " + nginx + "@" + sha("5"),
	}; !slices.Equal(u.f.reads, want) {
		t.Errorf("a check reads %q, want %q", u.f.reads, want)
	}

	u.f.down[nginx+"@"+sha("4")] = errors.New("it is gone")
	if c := u.checked("behind"); c.GetState() != pb.ImageCheck_STATE_UPDATE_AVAILABLE || c.GetNewVersion() != "1.1" || c.GetError() != "a version: it is gone" {
		t.Errorf("the check of behind, a version of which can't be read, = %v", c)
	}
	u.f.away[u.b] = connect.NewError(connect.CodeUnavailable, "no answer")
	u.wantCheck("behind", pb.ImageCheck_STATE_CURRENT, "") // the copy that answered
	u.wantCheck("behind2", pb.ImageCheck_STATE_UNKNOWN, "node-b: no answer")
	u.wantCheck("app1", pb.ImageCheck_STATE_CURRENT, "")
}

// A container that an update pinned is behind by its pin, whichever copy
// answers; one with a copy that still runs the old image, which an update
// wouldn't change, is not current.
func TestCheckOfAPinnedContainer(t *testing.T) {
	u := newUpdatesFixture(t)
	if _, err := u.update("app1"); err != nil {
		t.Fatal(err)
	}
	u.n.work.Wait()
	u.runsOn(u.n.id, "app1", sha("2"))
	u.wantCheck("app1", pb.ImageCheck_STATE_UNKNOWN, "node-b still runs the old image")
	u.runsOn(u.b, "app1", sha("2"))
	u.wantCheck("app1", pb.ImageCheck_STATE_CURRENT, "")
	clear(u.f.copies)
	u.wantCheck("app1", pb.ImageCheck_STATE_CURRENT, "")
	u.f.tags[appImage+":latest"] = sha("3")
	u.wantCheck("app1", pb.ImageCheck_STATE_UPDATE_AVAILABLE, "")
}

// The leader shows what its last check found with each container, until the
// container's image changes, by an update or a file; and a check whose caller
// goes away finds nothing.
func TestTheLastCheckIsShown(t *testing.T) {
	u := newUpdatesFixture(t)
	if c := u.shown("app1").GetImageCheck(); c != nil {
		t.Errorf("before any check, app1 shows %v", c)
	}
	u.checked("app1")
	if c := u.shown("app1").GetImageCheck(); c.GetState() != pb.ImageCheck_STATE_UPDATE_AVAILABLE {
		t.Errorf("app1 shows %v, want the check's UPDATE_AVAILABLE", c)
	}
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := u.images.Check(stopped, &pb.ImagesServiceCheckRequest{}); connect.CodeOf(err) != connect.CodeCanceled {
		t.Errorf("a check whose caller went away = %v, want Canceled", err)
	}
	if u.shown("app1").GetImageCheck() == nil {
		t.Error("a check that was stopped took away the last one's result")
	}
	if _, err := u.update("app1"); err != nil {
		t.Fatal(err)
	}
	u.n.work.Wait()
	if c := u.shown("app1").GetImageCheck(); c != nil {
		t.Errorf("once updated, app1 shows %v, want no check", c)
	}
	u.checked("app1")
	if _, err := u.s.Update(t.Context(), &pb.WorkloadsServiceUpdateRequest{Name: "app1", Version: u.shown("app1").GetVersion(), Source: fileSource("[Container]\nImage=" + appImage + ":other\n")}); err != nil {
		t.Fatal(err)
	}
	if c := u.shown("app1").GetImageCheck(); c != nil {
		t.Errorf("once its file names another image, app1 shows %v, want no check", c)
	}
}

func newTestUpdates(n *fakeNode) *imageUpdates {
	return newImageUpdates(Config{
		Node: n, Images: n.images, ImageDigests: n.images.digestsOn, PullImage: n.images.pull,
		Errors: Errors{NotLeader: errNotLeading, NoLeader: errNoneLeads}, Log: slog.New(slog.DiscardHandler),
	})
}
