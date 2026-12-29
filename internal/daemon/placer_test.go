package daemon

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/placement"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/store"
)

// fakeRegistry is the registry of a test's node (Config.Registry): it
// publishes every image for linux/amd64 and linux/arm64, unless the test
// makes it fail, and counts the reads of each image's platforms. No test
// reads an image's folders.
type fakeRegistry struct {
	mu     sync.Mutex
	err    error              // every read fails with it, if not nil
	onRead func(image string) // called, if not nil, as each read begins
	reads  map[string]int
}

func newFakeRegistry() *fakeRegistry { return &fakeRegistry{reads: map[string]int{}} }

// published is what the fake registry answers for every image.
var published = []registry.Platform{{OS: "linux", Arch: "amd64"}, {OS: "linux", Arch: "arm64", Variant: "v8"}}

func (r *fakeRegistry) Platforms(_ context.Context, image string) ([]registry.Platform, error) {
	r.mu.Lock()
	r.reads[image]++
	onRead, err := r.onRead, r.err
	r.mu.Unlock()
	if onRead != nil {
		onRead(image)
	}
	if err != nil {
		return nil, err
	}
	return slices.Clone(published), nil
}

func (*fakeRegistry) Digest(context.Context, string) (string, error) {
	return "", errors.New("the daemon's tests read no image's digest")
}

func (*fakeRegistry) Version(context.Context, string) (string, error) {
	return "", errors.New("the daemon's tests read no image's version")
}

func (*fakeRegistry) Folders(context.Context, string) ([]string, error) {
	return nil, errors.New("the daemon's tests read no image's folders")
}

// fail makes every later read fail with err.
func (r *fakeRegistry) fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

// during has every later read call f as it begins.
func (r *fakeRegistry) during(f func(image string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onRead = f
}

// readsOf is how often image has been read.
func (r *fakeRegistry) readsOf(image string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads[image]
}

// registryOf is the registry core reads platforms from: the fake that every
// test's Config has.
func registryOf(core *Core) *fakeRegistry { return core.cfg.Registry.(*fakeRegistry) }

// busybox is the image of the containers these tests place.
const busybox = "docker.io/library/busybox:1.37"

// containerFile returns the file of a container that runs image, with the
// lines homestead in its [Homestead] section.
func containerFile(image string, homestead ...string) []byte {
	return []byte("[Homestead]\n" + strings.Join(homestead, "\n") + "\n\n[Container]\nImage=" + image + "\n")
}

// nodesLine is the [Homestead] line that lists ids as the nodes a container
// may run on.
func nodesLine(ids ...uuid.UUID) string {
	words := make([]string, len(ids))
	for i, id := range ids {
		words[i] = id.String()
	}
	return "Nodes=" + strings.Join(words, " ")
}

// addWorker writes, through core, the record of a new approved worker called
// name, on a Linux machine with an arm64 CPU, and returns its ID. A worker's
// priority is NEVER, so its heartbeats change neither who leads nor whom core
// merges with.
func addWorker(t *testing.T, core *Core, name string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	addWorkerWithID(t, core, id, name)
	return id
}

// addWorkerWithID is addWorker, for a worker whose ID is id.
func addWorkerWithID(t *testing.T, core *Core, id uuid.UUID, name string) {
	t.Helper()
	rec := recordstest.Node(t, id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NEVER)
	rec.Name = name
	rec.Facts = &pb.Facts{Os: "linux", Arch: "arm64"}
	putNode(t, core, rec)
}

// hear has core's table hear a heartbeat from node now, which connects it for
// membership.DownAfter.
func hear(core *Core, c clock.Clock, node uuid.UUID) {
	core.Table().Observe(membership.Heartbeat{From: node, Report: membership.Report{Tier: 3}, Wall: c.Now()})
}

// placeNow runs a placement pass on core, then the reads of image platforms
// it asks for, then the pass that writes them, as the placer and the
// platform reader do in turn. Each pass must work.
func placeNow(t *testing.T, core *Core) {
	t.Helper()
	if err := core.place(); err != nil {
		t.Fatalf("a placement pass failed: %v", err)
	}
	core.readWantedPlatforms(t.Context())
	if err := core.place(); err != nil {
		t.Fatalf("a placement pass failed: %v", err)
	}
}

// assignmentNamed returns the live assignment record of the container name
// in core's store; ok is false if there is none.
func assignmentNamed(t *testing.T, core *Core, name string) (records.Assignment, bool) {
	t.Helper()
	all, err := records.Assignments(core.Store())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range all {
		if a.Name == name {
			return a, true
		}
	}
	return records.Assignment{}, false
}

// assignmentOf returns the assignment record of the container name in core's
// store, which must hold one.
func assignmentOf(t *testing.T, core *Core, name string) records.Assignment {
	t.Helper()
	a, ok := assignmentNamed(t, core, name)
	if !ok {
		t.Fatalf("the store holds no assignment record of %s", name)
	}
	return a
}

// latest returns the stamp of the latest write to core's store.
func latest(t *testing.T, core *Core) hlc.Stamp {
	t.Helper()
	stamp, err := core.Store().Latest()
	if err != nil {
		t.Fatal(err)
	}
	return stamp
}

// startPlacer runs core's placer, and its platform reader, until the test
// ends.
func startPlacer(t *testing.T, core *Core) {
	t.Helper()
	startTask(t, "runPlacer", core.runPlacer)
	startTask(t, "runPlatformReader", core.runPlatformReader)
}

// A Config with no Registry is refused, naming it: the leader reads the
// platforms of every container's image.
func TestConfigRequiresRegistry(t *testing.T) {
	cfg := testConfig(t.TempDir(), clock.NewFake(start))
	cfg.Registry = nil
	const says = "Config.Registry is required"
	if _, err := NewCore(cfg); err == nil || !strings.Contains(err.Error(), says) {
		t.Errorf("NewCore with no Registry = %v, want an error saying %q", err, says)
	}
}

// The placer places a new container as a store change wakes it: its
// assignment record names the node chosen, with the image's platforms, read
// once, and the reason of each node not used.
func TestPlacerWritesAssignment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		core, _ := bootstrapped(t, fake)
		worker := addWorker(t, core, "worker")
		hear(core, fake, worker)
		startStoreWatch(t, core)
		startPlacer(t, core)

		writeWorkload(t, core, "web", containerFile(busybox, "Copies=1", nodesLine(worker)))
		synctest.Wait()
		a := assignmentOf(t, core, "web")
		if want := []uuid.UUID{worker}; !slices.Equal(a.Nodes, want) {
			t.Errorf("the container is assigned to %v, want %v", a.Nodes, want)
		}
		var platforms []registry.Platform
		for _, p := range a.Rec.GetPlatforms() {
			platforms = append(platforms, registry.Platform{OS: p.GetOs(), Arch: p.GetArch(), Variant: p.GetVariant()})
		}
		if !slices.Equal(platforms, published) || a.Rec.GetPlatformsImage() != busybox || !a.Rec.GetPlatformsRead().AsTime().Equal(start) {
			t.Errorf("the assignment holds the platforms %v of %q, read at %v; want %v of %q, read at %v",
				platforms, a.Rec.GetPlatformsImage(), a.Rec.GetPlatformsRead().AsTime(), published, busybox, start)
		}
		wantUnplaced := []*pb.Unplaced{{NodeId: core.ID().String(), Reason: "not in this container's node list"}}
		if !slices.EqualFunc(a.Rec.GetUnplaced(), wantUnplaced, func(x, y *pb.Unplaced) bool { return proto.Equal(x, y) }) {
			t.Errorf("the assignment gives the reasons %v, want %v", a.Rec.GetUnplaced(), wantUnplaced)
		}
		if n := registryOf(core).readsOf(busybox); n != 1 {
			t.Errorf("the image was read %d times, want once", n)
		}
	})
}

// The placer records a number of copies' spares: the connected worker the
// copy did not take, not the worker it never heard from. A container on
// every node has none recorded.
func TestPlacerWritesSpares(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	one, two := addWorker(t, core, "one"), addWorker(t, core, "two")
	silent := addWorker(t, core, "silent")
	hear(core, fake, one)
	hear(core, fake, two)
	writeWorkload(t, core, "web", containerFile(busybox, "Copies=1", nodesLine(one, two, silent)))
	writeWorkload(t, core, "all", containerFile(busybox, "Copies=all", nodesLine(one, two, silent)))
	placeNow(t, core)

	a := assignmentOf(t, core, "web")
	if len(a.Nodes) != 1 || (a.Nodes[0] != one && a.Nodes[0] != two) {
		t.Fatalf("web is assigned to %v, want one or two", a.Nodes)
	}
	spare := one
	if a.Nodes[0] == one {
		spare = two
	}
	if got := a.Rec.GetSpares(); got == nil || !slices.Equal(got.GetIds(), []string{spare.String()}) {
		t.Errorf("web's spares = %v, want %v alone", got, spare)
	}
	if got := assignmentOf(t, core, "all").Rec.GetSpares(); got != nil {
		t.Errorf("a container on every node has spares %v recorded, want none", got)
	}
}

// A pass that would write what the store holds already writes nothing.
func TestPlacerWritesOnlyChanges(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	writeWorkload(t, core, "web", containerFile(busybox, "Copies=1"))
	placeNow(t, core)
	before := latest(t, core)
	placeNow(t, core)
	if after := latest(t, core); after != before {
		t.Errorf("a pass with nothing changed wrote the store: its latest stamp went from %v to %v", before, after)
	}
}

// A node that does not lead places nothing, and reads no image: a pass is
// refused by the write path's check. A new leader keeps the assignments it
// finds, writing nothing, and reads no image that is not due. A node it has
// never heard from has been disconnected since it began leading: a copy
// with Failover=move moves off it 5 minutes after that, and not before.
func TestNewLeaderKeepsAssignments(t *testing.T) {
	fake := clock.NewFake(start)
	first, dir := bootstrapped(t, fake)
	a, b := addWorker(t, first, "a"), addWorker(t, first, "b")
	hear(first, fake, a)
	hear(first, fake, b)
	writeWorkload(t, first, "web", containerFile(busybox, "Copies=1", "Failover=move", nodesLine(a, b)))
	placeNow(t, first)
	on := assignmentOf(t, first, "web").Nodes
	if len(on) != 1 {
		t.Fatalf("the container is assigned to %v, want one node", on)
	}
	other := a
	if on[0] == a {
		other = b
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	restarted := newCore(t, dir, fake) // serves its probation
	if err := restarted.place(); !errors.Is(err, ErrNoLeader) {
		t.Fatalf("a pass during probation = %v, want ErrNoLeader", err)
	}
	fake.Advance(restarted.probationPeriod())
	if !restarted.IsLeader() {
		t.Fatal("the restarted node does not lead once its probation has passed")
	}
	hear(restarted, fake, other)
	before := latest(t, restarted)
	placeNow(t, restarted)
	if after := latest(t, restarted); after != before {
		t.Errorf("the new leader wrote the store: its latest stamp went from %v to %v", before, after)
	}
	if n := registryOf(restarted).readsOf(busybox); n != 0 {
		t.Errorf("the new leader read the image %d times, want none: it was read %v ago", n, restarted.probationPeriod())
	}

	fake.Advance(placement.MoveAfter - time.Second)
	hear(restarted, fake, other)
	placeNow(t, restarted)
	if got := assignmentOf(t, restarted, "web").Nodes; !slices.Equal(got, on) {
		t.Fatalf("1s short of %v after the new leader began leading, the container is assigned to %v, want %v", placement.MoveAfter, got, on)
	}
	fake.Advance(time.Second)
	hear(restarted, fake, other)
	placeNow(t, restarted)
	if got, want := assignmentOf(t, restarted, "web").Nodes, []uuid.UUID{other}; !slices.Equal(got, want) {
		t.Errorf("%v after the new leader began leading, the container is assigned to %v, want %v", placement.MoveAfter, got, want)
	}
}

// A node heard from has been disconnected since its latest heartbeat, not
// since this node began leading: a copy with Failover=move moves off it 5
// minutes after that heartbeat, and not before.
func TestFailoverCountsFromTheLatestHeartbeat(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	a, b := addWorker(t, core, "a"), addWorker(t, core, "b")
	hear(core, fake, a)
	hear(core, fake, b)
	writeWorkload(t, core, "web", containerFile(busybox, "Copies=1", "Failover=move", nodesLine(a, b)))
	placeNow(t, core)
	on := assignmentOf(t, core, "web").Nodes
	if len(on) != 1 {
		t.Fatalf("the container is assigned to %v, want one node", on)
	}
	other := a
	if on[0] == a {
		other = b
	}

	fake.Advance(time.Minute)
	hear(core, fake, on[0]) // its last heartbeat
	hear(core, fake, other)
	fake.Advance(placement.MoveAfter - time.Second)
	hear(core, fake, other)
	placeNow(t, core)
	if got := assignmentOf(t, core, "web").Nodes; !slices.Equal(got, on) {
		t.Fatalf("1s short of %v after the node's last heartbeat, the container is assigned to %v, want %v", placement.MoveAfter, got, on)
	}
	fake.Advance(time.Second)
	hear(core, fake, other)
	placeNow(t, core)
	if got, want := assignmentOf(t, core, "web").Nodes, []uuid.UUID{other}; !slices.Equal(got, want) {
		t.Errorf("%v after the node's last heartbeat, the container is assigned to %v, want %v", placement.MoveAfter, got, want)
	}
}

// A run of the placer times a node it has never heard from as disconnected
// since the run began, not since an earlier pass found this node leading.
func TestPlacerTimesUnheardNodesFromItsStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		core, _ := bootstrapped(t, fake)
		heard, unheard := addWorker(t, core, "heard"), addWorker(t, core, "unheard")
		writeWorkload(t, core, "web", containerFile(busybox, "Copies=1", "Failover=move", nodesLine(heard, unheard)))
		r, err := records.AssignmentRecord("web", &pb.AssignmentRecord{
			Nodes:          []string{unheard.String()},
			Platforms:      []*pb.Platform{{Os: "linux", Arch: "arm64"}},
			PlatformsImage: busybox,
			PlatformsRead:  timestamppb.New(start),
			PlatformsTried: timestamppb.New(start),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := core.Write(r.Key, r.Value); err != nil {
			t.Fatal(err)
		}
		hear(core, fake, heard)
		placeNow(t, core) // finds this node leading, at start
		want := []uuid.UUID{unheard}
		if got := assignmentOf(t, core, "web").Nodes; !slices.Equal(got, want) {
			t.Fatalf("the container is assigned to %v, want %v, where it was", got, want)
		}

		fake.Advance(placement.MoveAfter)
		hear(core, fake, heard)
		startPlacer(t, core)
		synctest.Wait()
		if got := assignmentOf(t, core, "web").Nodes; !slices.Equal(got, want) {
			t.Errorf("as the placer starts, %v after an earlier pass, the container is assigned to %v; want %v, where it was", placement.MoveAfter, got, want)
		}
	})
}

// Containers that run the same image share each read of its platforms.
func TestContainersOfOneImageShareARead(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	writeWorkload(t, core, "web", containerFile(busybox, "Copies=1"))
	writeWorkload(t, core, "worker", containerFile(busybox, "Copies=1"))
	placeNow(t, core)
	if n := registryOf(core).readsOf(busybox); n != 1 {
		t.Errorf("two containers of one image read it %d times, want once", n)
	}
	for _, name := range []string{"web", "worker"} {
		if a := assignmentOf(t, core, name); a.Rec.GetPlatformsRead() == nil || len(a.Nodes) != 1 {
			t.Errorf("%s is assigned to %v, with platforms read at %v; want this node, by a list read", name, a.Nodes, a.Rec.GetPlatformsRead())
		}
	}
	fake.Advance(platformsRefresh)
	placeNow(t, core)
	if n := registryOf(core).readsOf(busybox); n != 2 {
		t.Errorf("24h later, two containers of one image have read it %d times, want twice", n)
	}
}

// A pass never waits for a read of an image's platforms: while one hangs,
// the placer moves a copy with Failover=move off a node disconnected for 5
// minutes, and not before, by the list it has.
func TestPlacerDoesNotWaitForARead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		core, _ := bootstrapped(t, fake)
		a, b := addWorker(t, core, "a"), addWorker(t, core, "b")
		hear(core, fake, a)
		hear(core, fake, b)
		startStoreWatch(t, core)
		startPlacer(t, core)
		writeWorkload(t, core, "web", containerFile(busybox, "Copies=1", "Failover=move", nodesLine(a, b)))
		synctest.Wait()
		on := assignmentOf(t, core, "web").Nodes
		if len(on) != 1 {
			t.Fatalf("the container is assigned to %v, want one node", on)
		}
		other := a
		if on[0] == a {
			other = b
		}

		release := make(chan struct{})
		defer close(release)
		reg := registryOf(core)
		reg.during(func(string) { <-release }) // every read hangs, until the test ends
		const updated = "docker.io/library/busybox:1.36"
		writeWorkload(t, core, "web", containerFile(updated, "Copies=1", "Failover=move", nodesLine(a, b)))
		synctest.Wait()
		if n := reg.readsOf(updated); n != 1 {
			t.Fatalf("the new image has been read %d times, want once: the read that hangs", n)
		}

		fake.Advance(placement.MoveAfter - time.Second)
		hear(core, fake, other)
		synctest.Wait()
		if got := assignmentOf(t, core, "web").Nodes; !slices.Equal(got, on) {
			t.Fatalf("1s short of %v after the node's last heartbeat, the container is assigned to %v, want %v", placement.MoveAfter, got, on)
		}
		fake.Advance(time.Second)
		hear(core, fake, other)
		synctest.Wait()
		if got, want := assignmentOf(t, core, "web").Nodes, []uuid.UUID{other}; !slices.Equal(got, want) {
			t.Errorf("%v after the node's last heartbeat, with a read hanging, the container is assigned to %v, want %v", placement.MoveAfter, got, want)
		}
	})
}

// An image is read as its container is created, and again as its Image=
// changes; then every 24 hours, and every 10 minutes while its last read
// failed (spec §5.3).
func TestPlatformsSchedule(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	reg := registryOf(core)
	wantReads := func(image string, want int, when string) {
		t.Helper()
		if got := reg.readsOf(image); got != want {
			t.Fatalf("%s, %s has been read %d times, want %d", when, image, got, want)
		}
	}

	writeWorkload(t, core, "web", containerFile(busybox, "Copies=1"))
	placeNow(t, core)
	placeNow(t, core)
	wantReads(busybox, 1, "once the container is created")
	fake.Advance(24*time.Hour - time.Second)
	placeNow(t, core)
	wantReads(busybox, 1, "1s short of 24h after the read")
	fake.Advance(time.Second)
	placeNow(t, core)
	wantReads(busybox, 2, "24h after the read")

	const updated = "docker.io/library/busybox:1.36"
	writeWorkload(t, core, "web", containerFile(updated, "Copies=1"))
	placeNow(t, core)
	wantReads(updated, 1, "once Image= changes")

	reg.fail(errors.New("connection refused"))
	fake.Advance(24 * time.Hour)
	placeNow(t, core)
	wantReads(updated, 2, "24h after the read")
	fake.Advance(10*time.Minute - time.Second)
	placeNow(t, core)
	wantReads(updated, 2, "1s short of 10m after a failed read")
	fake.Advance(time.Second)
	placeNow(t, core)
	wantReads(updated, 3, "10m after a failed read")
}

// A read that fails leaves a container with an earlier list placed by it,
// and records the error; a container whose platforms have never been read is
// placed nowhere, with the error (spec §5.3).
func TestPlatformsFailureKeepsList(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	writeWorkload(t, core, "kept", containerFile(busybox, "Copies=1"))
	placeNow(t, core)
	before := assignmentOf(t, core, "kept")
	if len(before.Nodes) != 1 {
		t.Fatalf("the container is assigned to %v, want this node", before.Nodes)
	}

	registryOf(core).fail(errors.New("connection refused"))
	fake.Advance(24 * time.Hour)
	writeWorkload(t, core, "never", containerFile(busybox, "Copies=1"))
	placeNow(t, core)
	const says = "can't read the image's platforms from docker.io: connection refused"

	kept := assignmentOf(t, core, "kept")
	if !slices.Equal(kept.Nodes, before.Nodes) {
		t.Errorf("after a failed read, the container with an earlier list is assigned to %v, want %v as it was", kept.Nodes, before.Nodes)
	}
	if !slices.EqualFunc(kept.Rec.GetPlatforms(), before.Rec.GetPlatforms(), func(x, y *pb.Platform) bool { return proto.Equal(x, y) }) ||
		!proto.Equal(kept.Rec.GetPlatformsRead(), before.Rec.GetPlatformsRead()) {
		t.Errorf("after a failed read, the earlier list is %v, read at %v; want %v, read at %v, as it was",
			kept.Rec.GetPlatforms(), kept.Rec.GetPlatformsRead().AsTime(), before.Rec.GetPlatforms(), before.Rec.GetPlatformsRead().AsTime())
	}
	if got := kept.Rec.GetPlatformsError(); got != says {
		t.Errorf("after a failed read, the error is %q, want %q", got, says)
	}
	if got := kept.Rec.GetPlatformsTried().AsTime(); !got.Equal(fake.Now()) {
		t.Errorf("the failed read was tried at %v, want %v", got, fake.Now())
	}

	never := assignmentOf(t, core, "never")
	if len(never.Nodes) != 0 || len(never.Rec.GetPlatforms()) != 0 || never.Rec.GetPlatformsRead() != nil {
		t.Errorf("a container whose platforms were never read is assigned to %v, with the platforms %v read at %v; want none",
			never.Nodes, never.Rec.GetPlatforms(), never.Rec.GetPlatformsRead())
	}
	if got := never.Rec.GetPlatformsError(); got != says {
		t.Errorf("a container whose platforms were never read has the error %q, want %q", got, says)
	}
}

// A registry's error goes into the assignment record as valid UTF-8, which a
// protobuf string must be, and cut to at most 1 KiB, at a character's start:
// an error that is neither still gives a record that marshals and passes
// records.Check, so the pass places the container, and every other.
func TestPlatformsErrorIsValidAndShort(t *testing.T) {
	const prefix = "can't read the image's platforms from docker.io: "
	for name, tc := range map[string]struct {
		err  string
		want string // the record's platforms_error, or "" for any of 1 KiB
	}{
		"not UTF-8": {err: "bad \xff\xfe answer", want: prefix + "bad \uFFFD answer"},
		"too long":  {err: strings.Repeat("é", 64<<10)},
	} {
		t.Run(name, func(t *testing.T) {
			core, _ := bootstrapped(t, clock.NewFake(start))
			registryOf(core).fail(errors.New(tc.err))
			writeWorkload(t, core, "web", containerFile(busybox, "Copies=1"))
			writeWorkload(t, core, "worker", containerFile("docker.io/library/nginx:1.27", "Copies=1"))
			placeNow(t, core)

			a := assignmentOf(t, core, "web")
			got := a.Rec.GetPlatformsError()
			if !utf8.ValidString(got) || len(got) > 1024 || !strings.HasPrefix(got, prefix) {
				t.Errorf("platforms_error is %d bytes, valid UTF-8: %v, starting %.60q; want valid UTF-8 of at most 1024 bytes, starting %q", len(got), utf8.ValidString(got), got, prefix)
			}
			if tc.want != "" && got != tc.want {
				t.Errorf("platforms_error = %q, want %q", got, tc.want)
			}
			if tc.want == "" && len(got) < 1024-utf8.UTFMax {
				t.Errorf("platforms_error is %d bytes, want it cut just short of 1024", len(got))
			}
			r, err := records.AssignmentRecord("web", a.Rec)
			if err != nil {
				t.Fatal(err)
			}
			if err := records.Check(r); err != nil {
				t.Errorf("the record fails records.Check: %v", err)
			}
			if w := assignmentOf(t, core, "worker"); w.Rec.GetPlatformsError() == "" {
				t.Errorf("the other container's record holds no read error, want the pass to have written it too")
			}
		})
	}
}

// The platform reader reads no image once its node no longer leads: a node
// deposed during one read reads no other, and no pass writes the read.
func TestPlatformReaderReadsNothingOnceDeposed(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	peer := withPeer(t, core, fake)
	if err := core.UpdateNode(peer, func(rec *pb.NodeRecord) (*pb.NodeRecord, error) {
		rec.Facts = &pb.Facts{Os: "linux", Arch: "arm64"}
		return rec, nil
	}); err != nil {
		t.Fatal(err)
	}
	const other = "docker.io/library/busybox:1.36"
	writeWorkload(t, core, "first", containerFile(busybox, "Copies=1"))
	writeWorkload(t, core, "second", containerFile(other, "Copies=1"))
	if err := core.place(); err != nil { // asks for both images' reads
		t.Fatal(err)
	}
	reg := registryOf(core)
	reg.during(func(string) {
		reg.during(nil)
		promote(t, core, peer)
	})
	core.readWantedPlatforms(t.Context())
	if a, b := reg.readsOf(busybox), reg.readsOf(other); a+b != 1 {
		t.Errorf("the images were read %d and %d times, want one read in all: the one during which the node was deposed", a, b)
	}
	if err := core.place(); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("a pass on the deposed node = %v, want ErrNotLeader", err)
	}
	if read := assignmentOf(t, core, "first").Rec.GetPlatformsTried(); read != nil {
		t.Errorf("the deposed node wrote the read it made, tried at %v, want none written", read.AsTime())
	}
	if kept := core.platformReads.finished(map[string]bool{busybox: true, other: true}); len(kept) != 0 {
		t.Errorf("the deposed node keeps the reads %v for a later pass, want none: they were made for its lead", kept)
	}
}

// A platform reader that stops, as its node loses its lead during a read, with
// another image still wanted, reads that image once a pass finds the node
// leading again, though no pass saw the lead lost.
func TestPlatformReaderReadsAfterALeadLostAndRegained(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		core, _ := bootstrapped(t, fake)
		peer := withPeer(t, core, fake)
		if err := core.UpdateNode(peer, func(rec *pb.NodeRecord) (*pb.NodeRecord, error) {
			rec.Facts = &pb.Facts{Os: "linux", Arch: "arm64"}
			return rec, nil
		}); err != nil {
			t.Fatal(err)
		}
		const other = "docker.io/library/nginx:1.27" // read after busybox: the reader takes images in order
		writeWorkload(t, core, "first", containerFile(busybox, "Copies=1"))
		writeWorkload(t, core, "second", containerFile(other, "Copies=1"))
		reg := registryOf(core)
		var deposed error
		reg.during(func(string) {
			reg.during(nil)
			deposed = core.UpdateNode(peer, func(rec *pb.NodeRecord) (*pb.NodeRecord, error) {
				rec.Priority = pb.Priority_PRIORITY_PREFER
				return rec, nil
			})
		})
		if err := core.place(); err != nil { // asks for both images' reads
			t.Fatal(err)
		}
		startTask(t, "runPlatformReader", core.runPlatformReader) // reads at once
		if deposed != nil || core.IsLeader() {
			t.Fatalf("during the first read, the peer was made PREFER (%v), and the node leads: %v; want it deposed", deposed, core.IsLeader())
		}
		if n := reg.readsOf(other); n != 0 {
			t.Fatalf("the deposed node read %s %d times, want none", other, n)
		}

		// The peer says it may not lead, so the lead comes back to the node.
		core.Table().Observe(membership.Heartbeat{From: peer, Report: membership.Report{Tier: 3, Eligible: false}, Wall: fake.Now()})
		if !core.IsLeader() {
			t.Fatal("the node does not lead once its peer may not")
		}
		if err := core.place(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if n := reg.readsOf(other); n != 1 {
			t.Fatalf("once the node leads again, %s has been read %d times, want once", other, n)
		}
		if err := core.place(); err != nil {
			t.Fatal(err)
		}
		if a := assignmentOf(t, core, "second"); a.Rec.GetPlatformsRead() == nil || len(a.Nodes) != 1 {
			t.Errorf("second is assigned to %v, with platforms read at %v; want one node, by a list read", a.Nodes, a.Rec.GetPlatformsRead())
		}
	})
}

// Deleting a container deletes its assignment record.
func TestDeletedContainerLosesAssignment(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	writeWorkload(t, core, "web", containerFile(busybox, "Copies=1"))
	placeNow(t, core)
	assignmentOf(t, core, "web")
	if err := core.Delete(store.Key{Kind: store.KindWorkload, ID: "web"}); err != nil {
		t.Fatal(err)
	}
	placeNow(t, core)
	if _, ok := assignmentNamed(t, core, "web"); ok {
		t.Error("once the container is deleted, its assignment record is there; want it gone")
	}
}

// An assignment lists each node of Nodes= whose record is REMOVED (spec
// §5.5), which removal trims to its ID, its keys, its state and removed_at.
func TestPlacerListsRemovedNodes(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	kept, gone := addWorker(t, core, "kept"), addWorker(t, core, "gone")
	writeWorkload(t, core, "web", containerFile(busybox, "Copies=1", nodesLine(gone, kept)))
	if err := core.RemoveNode(gone, false); err != nil {
		t.Fatal(err)
	}
	placeNow(t, core)
	if got, want := assignmentOf(t, core, "web").Rec.GetRemovedNodes(), []string{gone.String()}; !slices.Equal(got, want) {
		t.Errorf("the assignment lists the removed nodes %q, want %q", got, want)
	}
}

// An approved node whose facts name no OS or CPU type fails the pass, which
// names it and writes nothing; the failure is logged once, at Error.
func TestPlacementOfANodeWithNoFactsFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, lines := newLoggingCore(t, t.TempDir(), clock.NewFake(start))
		if err := core.Bootstrap("first"); err != nil {
			t.Fatal(err)
		}
		lines.Take() // Bootstrap's own, not under test here
		bare := recordstest.Node(t, uuid.New(), pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NEVER)
		putNode(t, core, bare)
		writeWorkload(t, core, "web", containerFile(busybox, "Copies=1"))
		if err := core.place(); err == nil || !strings.Contains(err.Error(), bare.GetId()) {
			t.Fatalf("a pass with a node that has no facts = %v, want an error naming it", err)
		}
		if _, ok := assignmentNamed(t, core, "web"); ok {
			t.Fatal("the failed pass wrote an assignment")
		}

		startPlacer(t, core)
		core.wakePlacer()
		synctest.Wait()
		got := lines.Take()
		if len(got) != 1 || !strings.HasPrefix(got[0], "ERROR placement failed") {
			t.Errorf("the placer logged %q, want one line: ERROR placement failed", got)
		}
	})
}

// wantFailedPrecondition fails the test unless err is FailedPrecondition, with
// a message that holds says.
func wantFailedPrecondition(t *testing.T, what string, err error, says string) {
	t.Helper()
	cerr, ok := errors.AsType[*connect.Error](err)
	if !ok || cerr.Code() != connect.CodeFailedPrecondition || !strings.Contains(cerr.Message(), says) {
		t.Fatalf("%s = %v, want FailedPrecondition saying %q", what, err, says)
	}
}

// hearBlocked has core's table hear a heartbeat from node now, which
// connects it for membership.DownAfter, whose Doctor checks block containers
// there: Podman is not installed.
func hearBlocked(core *Core, c clock.Clock, node uuid.UUID) {
	checks := []doctor.Check{{Name: "Podman", Found: "not installed"}}
	core.Table().Observe(membership.Heartbeat{From: node, Report: membership.Report{Tier: 3, Checks: checks}, Wall: c.Now()})
}

// Move takes a copy of a container with Failover=stay off its node, which is
// disconnected, to another node, which later passes keep. It refuses a
// container with Copies=all, a copy whose node is connected, a container with
// Failover=move, a node that runs no copy, and a copy no other node can take,
// naming why each could not: it is not listed, offline or blocked.
func TestMoveCopy(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	x, y, off, blocked := addWorker(t, core, "x"), addWorker(t, core, "y"), addWorker(t, core, "off"), addWorker(t, core, "blocked")
	hear(core, fake, x)
	hear(core, fake, y)
	hearBlocked(core, fake, blocked)
	writeWorkload(t, core, "web", containerFile(busybox, "Copies=1", "Failover=stay", nodesLine(x, y)))
	placeNow(t, core)
	from := assignmentOf(t, core, "web").Nodes[0]
	to := x
	if from == x {
		to = y
	}
	writeWorkload(t, core, "everywhere", containerFile(busybox, "Copies=all"))
	writeWorkload(t, core, "mover", containerFile(busybox, "Copies=1", "Failover=move", nodesLine(from)))
	writeWorkload(t, core, "lonely", containerFile(busybox, "Copies=1", "Failover=stay", nodesLine(from)))
	writeWorkload(t, core, "stuck", containerFile(busybox, "Copies=1", "Failover=stay", nodesLine(from, off)))
	writeWorkload(t, core, "held", containerFile(busybox, "Copies=1", "Failover=stay", nodesLine(from, blocked)))
	placeNow(t, core)

	wantFailedPrecondition(t, "Move off a connected node", core.MoveCopy(t.Context(), "web", from), "is connected")

	fake.Advance(membership.DownAfter + time.Second)
	hear(core, fake, to)
	hearBlocked(core, fake, blocked)
	wantFailedPrecondition(t, "Move of a container with Copies=all", core.MoveCopy(t.Context(), "everywhere", from), "Copies=all")
	wantFailedPrecondition(t, "Move of a container with Failover=move", core.MoveCopy(t.Context(), "mover", from), "Failover=move")
	wantFailedPrecondition(t, "Move off a node that runs no copy", core.MoveCopy(t.Context(), "web", to), "runs no copy")
	wantFailedPrecondition(t, "Move of a copy no other node can take", core.MoveCopy(t.Context(), "lonely", from), "not in this container's node list")
	wantFailedPrecondition(t, "Move of a copy whose other node is offline", core.MoveCopy(t.Context(), "stuck", from), core.nodeLabel(off)+": offline")
	wantFailedPrecondition(t, "Move of a copy whose other node is blocked", core.MoveCopy(t.Context(), "held", from), core.nodeLabel(blocked)+": blocked: Podman: not installed")
	for _, name := range []string{"lonely", "stuck", "held"} {
		if got, want := assignmentOf(t, core, name).Nodes, []uuid.UUID{from}; !slices.Equal(got, want) {
			t.Errorf("after a refused Move, %s is assigned to %v, want %v as it was", name, got, want)
		}
	}
	err := core.MoveCopy(t.Context(), "gone", from)
	if cerr, ok := errors.AsType[*connect.Error](err); !ok || cerr.Code() != connect.CodeNotFound {
		t.Errorf("Move of a container that does not exist = %v, want NotFound", err)
	}

	if err := core.MoveCopy(t.Context(), "web", from); err != nil {
		t.Fatalf("Move of a copy with Failover=stay off its disconnected node = %v", err)
	}
	if got, want := assignmentOf(t, core, "web").Nodes, []uuid.UUID{to}; !slices.Equal(got, want) {
		t.Fatalf("after Move, the container is assigned to %v, want %v", got, want)
	}
	placeNow(t, core)
	if got, want := assignmentOf(t, core, "web").Nodes, []uuid.UUID{to}; !slices.Equal(got, want) {
		t.Errorf("a pass after Move assigns the container to %v, want %v, where Move put it", got, want)
	}
}

// A group that one member's Failover=stay holds moves as one: Move of any
// member, one with Failover=move too, takes them all.
func TestMoveCopyOfAGroup(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	x, y := addWorker(t, core, "x"), addWorker(t, core, "y")
	hear(core, fake, x)
	hear(core, fake, y)
	writeWorkload(t, core, "app1", containerFile(busybox, "Copies=1", "Group=apps", nodesLine(x, y)))
	writeWorkload(t, core, "vpn1", containerFile(busybox, "Copies=1", "Group=apps", "Failover=stay", nodesLine(x, y)))
	placeNow(t, core)
	from := assignmentOf(t, core, "app1").Nodes[0]
	to := x
	if from == x {
		to = y
	}
	fake.Advance(placement.MoveAfter + time.Second)
	hear(core, fake, to)
	placeNow(t, core)
	if got := assignmentOf(t, core, "app1").Nodes; !slices.Equal(got, []uuid.UUID{from}) {
		t.Fatalf("a held group's member is assigned to %v, want %v", got, from)
	}
	if err := core.MoveCopy(t.Context(), "app1", from); err != nil {
		t.Fatalf("Move of a member of a held group = %v", err)
	}
	for _, name := range []string{"app1", "vpn1"} {
		if got := assignmentOf(t, core, name).Nodes; !slices.Equal(got, []uuid.UUID{to}) {
			t.Errorf("after Move, %s is assigned to %v, want %v", name, got, to)
		}
	}
}

// Move's refusal gives the other nodes' reasons in the order of the Nodes
// list, by node name, as the container's page does; not in node-ID order.
func TestMoveRefusalOrdersNodesByName(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	from := addWorker(t, core, "from")
	hear(core, fake, from)
	writeWorkload(t, core, "web", containerFile(busybox, "Copies=1", "Failover=stay", nodesLine(from)))
	placeNow(t, core)

	zed, amy := uuid.New(), uuid.New()
	if bytes.Compare(amy[:], zed[:]) < 0 {
		zed, amy = amy, zed // zed's ID comes first
	}
	addWorkerWithID(t, core, zed, "zed")
	addWorkerWithID(t, core, amy, "amy")
	writeWorkload(t, core, "web", containerFile(busybox, "Copies=1", "Failover=stay", nodesLine(from, zed, amy)))
	placeNow(t, core)
	if got, want := assignmentOf(t, core, "web").Nodes, []uuid.UUID{from}; !slices.Equal(got, want) {
		t.Fatalf("the container is assigned to %v, want %v", got, want)
	}

	fake.Advance(membership.DownAfter + time.Second)
	wantFailedPrecondition(t, "Move of a copy no other node can take", core.MoveCopy(t.Context(), "web", from),
		"no other node can take web's copy from from: amy: offline; first: not in this container's node list; zed: offline")
}
