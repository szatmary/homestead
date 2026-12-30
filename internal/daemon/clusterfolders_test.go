package daemon

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/placement"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/servicesctl/servicestest"
	"github.com/szatmary/homestead/internal/workload"
)

// addLeaderEligible writes, through core, the record of a new approved
// member called name, whose priority is AVOID, on a Linux machine with an
// arm64 CPU, and returns its ID: it keeps a copy of every Cluster folder in
// its services, and never leads while core, NORMAL, is connected.
func addLeaderEligible(t *testing.T, core *Core, name string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	rec := recordstest.Node(t, id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_AVOID)
	rec.Name = name
	rec.Facts = &pb.Facts{Os: "linux", Arch: "arm64"}
	putNode(t, core, rec)
	return id
}

// The leader puts the copy in charge of a container's Cluster folders on a
// leader-eligible node, which keeps a copy in its services, wherever the
// container runs: never on a worker that runs it.
func TestLeaderPutsTheCopyInChargeOnALeaderEligibleNode(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	workers := []uuid.UUID{addWorker(t, core, "pi-garage"), addWorker(t, core, "pi-den")}
	for _, w := range workers {
		hear(core, fake, w)
	}
	writeWorkload(t, core, "db", containerFile(busybox, "Copies=1", nodesLine(workers...), "ClusterFolder=/data"))
	placeNow(t, core)
	if got := assignmentOf(t, core, "db").Nodes; len(got) != 1 || !slices.Contains(workers, got[0]) {
		t.Fatalf("db is assigned to %v, want a worker its list names", got)
	}
	if got, want := clusterFoldersOf(t, core, "db"), (records.ClusterFolders{Name: "db", Owner: core.ID(), Generation: 1}); got != want {
		t.Errorf("the cluster-folders record is %+v, want %+v: the copy in charge on the leader-eligible node", got, want)
	}
}

// A container with Cluster folders places as any other, wherever their
// copies are: on the least loaded node its list names, a worker, which
// keeps no copy, and not on the leader-eligible node its list names too,
// whose copy is in charge, and which keeps it.
func TestClusterFolderContainerPlacesRegardlessOfItsCopies(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	worker, hub := addWorker(t, core, "pi-garage"), addLeaderEligible(t, core, "nuc-office")
	hear(core, fake, worker)
	hear(core, fake, hub)
	writeWorkload(t, core, "web", containerFile(busybox, "Copies=1", nodesLine(hub)))
	placeNow(t, core)
	writeClusterFolders(t, core, records.ClusterFolders{Name: "db", Owner: hub, Generation: 1})
	writeWorkload(t, core, "db", containerFile(busybox, "Copies=1", nodesLine(worker, hub), "ClusterFolder=/data"))
	placeNow(t, core)
	if got := assignmentOf(t, core, "db").Nodes; !slices.Equal(got, []uuid.UUID{worker}) {
		t.Errorf("db is assigned to %v, want [%s]: the worker, which runs nothing, not %s, whose copy is in charge, and which runs web", got, worker, hub)
	}
	if got, want := clusterFoldersOf(t, core, "db"), (records.ClusterFolders{Name: "db", Owner: hub, Generation: 1}); got != want {
		t.Errorf("the cluster-folders record is %+v, want %+v: the copy in charge where it was", got, want)
	}
}

// clusterFoldersOf returns the cluster-folders record of the container name in
// core's store, which must hold one.
func clusterFoldersOf(t *testing.T, core *Core, name string) records.ClusterFolders {
	t.Helper()
	all, err := records.ClusterFoldersAll(core.Store())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(all, func(r records.ClusterFolders) bool { return r.Name == name })
	if i < 0 {
		t.Fatalf("the store holds no cluster-folders record of %s", name)
	}
	return all[i]
}

// copyInChargeOf returns the node whose copy of the system folder name is
// in charge, once the leader has picked it, and the member knows it.
func copyInChargeOf(t *testing.T, leader, member *running, name string) uuid.UUID {
	t.Helper()
	var owner uuid.UUID
	leader.await(t, "the "+name+"'s folder has a copy in charge", func() bool {
		all, err := records.ClusterFoldersAll(leader.member(t).Store())
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(all, func(s records.ClusterFolders) bool { return s.Name == name })
		if i >= 0 {
			owner = all[i].Owner
		}
		return i >= 0
	})
	member.await(t, "the member knows the "+name+"'s copy in charge", func() bool {
		o, ok := member.member(t).systemOwner(name)
		return ok && o == owner
	})
	return owner
}

// writeClusterFolders has core, which leads, store r, a cluster-folders record.
func writeClusterFolders(t *testing.T, core *Core, r records.ClusterFolders) {
	t.Helper()
	rec := &pb.ClusterFoldersRecord{Owner: r.Owner.String(), Generation: r.Generation}
	if r.Previous != uuid.Nil {
		rec.Previous = r.Previous.String()
	}
	value, err := proto.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(records.ClusterFoldersKey(r.Name), value); err != nil {
		t.Fatal(err)
	}
}

// hearCopies has core's table hear a heartbeat from node now, which reports
// its services' copies of Cluster folders at positions.
func hearCopies(core *Core, c clock.Clock, node uuid.UUID, positions ...membership.MirrorPosition) {
	core.Table().Observe(membership.Heartbeat{From: node, Report: membership.Report{Tier: 3, Mirrors: positions}, Wall: c.Now()})
}

// toldFolder returns what core tells its services of the Cluster folder
// /data of the container name, which it must tell them.
func toldFolder(t *testing.T, core *Core, name string) *pb.ServicesClusterFolder {
	t.Helper()
	req, err := core.clusterFolders(core.Store())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(req.GetFolders(), func(f *pb.ServicesClusterFolder) bool { return f.GetContainer() == name && f.GetPath() == "/data" })
	if i < 0 {
		t.Fatalf("the services are told %v, and not %s's /data", req.GetFolders(), name)
	}
	return req.GetFolders()[i]
}

// The leader writes a container's cluster-folders record as charge moves: from a
// copy in charge gone for MoveAfter to the copy furthest along, by the
// positions the nodes' heartbeats report, though node ID alone would pick
// another, at one generation more, with the one before as previous, as it
// started in charge, as the copies' positions show. A pass that moves no
// charge writes nothing.
func TestChargeMovesToTheFurthestCopy(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	from := addLeaderEligible(t, core, "hub1")
	others := []uuid.UUID{addLeaderEligible(t, core, "nuc-office"), addLeaderEligible(t, core, "pi-den")}
	slices.SortFunc(others, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	behind, ahead := others[0], others[1]
	writeWorkload(t, core, "db", containerFile(busybox, "Copies=1", "ClusterFolder=/data"))
	writeClusterFolders(t, core, records.ClusterFolders{Name: "db", Owner: from, Generation: 1})
	copyAt := func(applied uint64) membership.MirrorPosition {
		return membership.MirrorPosition{Container: "db", Folder: "/data", Owner: from, Generation: 1, LogNumber: 1, Applied: applied}
	}
	hearCopies(core, fake, from, copyAt(9))
	fake.Advance(placement.MoveAfter)
	hearCopies(core, fake, behind, copyAt(5))
	hearCopies(core, fake, ahead, copyAt(9))
	placeNow(t, core)
	if got, want := clusterFoldersOf(t, core, "db"), (records.ClusterFolders{Name: "db", Owner: ahead, Generation: 2, Previous: from}); got != want {
		t.Fatalf("with its copy in charge gone, the cluster-folders record is %+v, want %+v, whose copy is furthest along", got, want)
	}
	placeNow(t, core)
	if got := clusterFoldersOf(t, core, "db"); got.Generation != 2 {
		t.Errorf("a pass that moves no charge writes generation %d, want 2", got.Generation)
	}
}

// chargeMove is db, with the Cluster folder /data, whose cluster-folders record
// says its charge moved at generation 2 to owner's copy from previous's: three
// connected leader-eligible nodes, whole the third. The leader's services
// report no copy: it never takes charge.
type chargeMove struct {
	fake                   *clock.Fake
	core                   *Core
	previous, owner, whole uuid.UUID
}

func newChargeMove(t *testing.T) *chargeMove {
	t.Helper()
	m := &chargeMove{fake: clock.NewFake(start)}
	m.core, _ = bootstrapped(t, m.fake)
	m.previous, m.owner, m.whole = addLeaderEligible(t, m.core, "hub1"), addLeaderEligible(t, m.core, "nuc-office"), addLeaderEligible(t, m.core, "pi-den")
	for _, id := range []uuid.UUID{m.previous, m.owner, m.whole} {
		hear(m.core, m.fake, id)
	}
	writeWorkload(t, m.core, "db", containerFile(busybox, "Copies=1", "ClusterFolder=/data"))
	writeClusterFolders(t, m.core, records.ClusterFolders{Name: "db", Owner: m.owner, Generation: 2, Previous: m.previous})
	return m
}

// copyOfPrevious is a copy of /data that holds previous's log of
// generation 1 up to applied.
func (m *chargeMove) copyOfPrevious(applied uint64) membership.MirrorPosition {
	return membership.MirrorPosition{Container: "db", Folder: "/data", Owner: m.previous, Generation: 1, LogNumber: 1, Applied: applied}
}

// copyOfOwner is a copy of /data that holds owner's log of generation 2,
// the one it started in charge at, up to applied.
func (m *chargeMove) copyOfOwner(applied uint64) membership.MirrorPosition {
	return membership.MirrorPosition{Container: "db", Folder: "/data", Owner: m.owner, Generation: 2, LogNumber: 1, Applied: applied}
}

// A copy in charge whose takeover was cut off midway, leaving it
// incomplete, loses charge once the copy in charge before it is removed,
// to a copy that is whole: the services are told the one before is gone,
// and the new copy in charge opens on its own copy. While the one before
// is still in the cluster's view, charge stays, and waits for its takeover.
func TestChargeLeavesACopyNothingCanComplete(t *testing.T) {
	for _, removed := range []bool{false, true} {
		t.Run(map[bool]string{false: "previous connected", true: "previous removed"}[removed], func(t *testing.T) {
			m := newChargeMove(t)
			incomplete := m.copyOfPrevious(5)
			incomplete.Differs, incomplete.CatchingUp = true, true
			hearCopies(m.core, m.fake, m.owner, incomplete)
			hearCopies(m.core, m.fake, m.whole, m.copyOfPrevious(9))
			if removed {
				putNode(t, m.core, recordstest.Node(t, m.previous, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NEVER))
			} else {
				hearCopies(m.core, m.fake, m.previous, m.copyOfPrevious(9))
			}
			placeNow(t, m.core)
			r := clusterFoldersOf(t, m.core, "db")
			if !removed {
				if want := (records.ClusterFolders{Name: "db", Owner: m.owner, Generation: 2, Previous: m.previous}); r != want {
					t.Fatalf("the cluster-folders record is %+v, want %+v, whose takeover can still complete", r, want)
				}
				return
			}
			if want := (records.ClusterFolders{Name: "db", Owner: m.whole, Generation: 3, Previous: m.previous}); r != want {
				t.Fatalf("the cluster-folders record is %+v, want %+v, whose copy is whole", r, want)
			}
			if f := toldFolder(t, m.core, "db"); !f.GetPreviousGone() {
				t.Errorf("the services are told %v, want the copy in charge before gone: the new one opens on its own copy", f)
			}
		})
	}
}

// Charge that moves while its copy in charge's takeover still waits, as
// that copy never started in charge, keeps the copy in charge before it as
// previous: the next copy in charge takes the calls that copy has, which
// the waiting one's lacks, as it would from the waiting one. Here the copy
// before is away a moment, not gone.
func TestChargeThatMovesWhileATakeoverWaitsKeepsThePreviousCopy(t *testing.T) {
	m := newChargeMove(t)
	hearCopies(m.core, m.fake, m.owner, m.copyOfPrevious(5))
	m.fake.Advance(placement.MoveAfter - membership.DownAfter - 2*time.Second)
	hearCopies(m.core, m.fake, m.previous, m.copyOfPrevious(9))
	m.fake.Advance(membership.DownAfter + 2*time.Second)
	hearCopies(m.core, m.fake, m.whole, m.copyOfPrevious(5))
	placeNow(t, m.core)
	if r, want := clusterFoldersOf(t, m.core, "db"), (records.ClusterFolders{Name: "db", Owner: m.whole, Generation: 3, Previous: m.previous}); r != want {
		t.Fatalf("after charge moved from a copy that never started in charge, the cluster-folders record is %+v, want %+v", r, want)
	}
	if f := toldFolder(t, m.core, "db"); f.GetPrevious() != m.previous.String() || f.GetPreviousGone() {
		t.Errorf("the services are told %v, want the new copy in charge to take %s's calls", f, m.previous)
	}
}

// A copy in charge that started, removed while disconnected, is the
// previous of the next: another copy reports its log, though its own
// reports are gone with it. The next copy in charge then opens on its own
// copy, which holds that log, and never rolls back to the older one's.
func TestRemovedCopyInChargeThatStartedIsThePrevious(t *testing.T) {
	m := newChargeMove(t)
	hearCopies(m.core, m.fake, m.owner, m.copyOfOwner(6))
	m.fake.Advance(membership.DownAfter + time.Second)
	hearCopies(m.core, m.fake, m.whole, m.copyOfOwner(6))
	hearCopies(m.core, m.fake, m.previous, m.copyOfPrevious(3))
	if err := m.core.RemoveNode(m.owner, false); err != nil {
		t.Fatal(err)
	}
	placeNow(t, m.core)
	if r, want := clusterFoldersOf(t, m.core, "db"), (records.ClusterFolders{Name: "db", Owner: m.whole, Generation: 3, Previous: m.owner}); r != want {
		t.Fatalf("after the removal of a copy in charge that started, the cluster-folders record is %+v, want %+v", r, want)
	}
	if f := toldFolder(t, m.core, "db"); f.GetPrevious() != m.owner.String() || !f.GetPreviousGone() {
		t.Errorf("the services are told %v, want the copy in charge before the removed one, gone", f)
	}
}

// A copy in charge none of whose own reports this leader holds, as when it
// was last heard before the leader started, started all the same when
// another copy holds its log: charge that moves from it names it as
// previous. When no copy holds its log, the previous stays.
func TestCopyInChargeStartedByAnotherCopysReport(t *testing.T) {
	for _, tc := range []struct {
		what     string
		other    func(m *chargeMove) membership.MirrorPosition
		previous func(m *chargeMove) uuid.UUID
	}{
		{"another copy holds its log", func(m *chargeMove) membership.MirrorPosition { return m.copyOfOwner(6) }, func(m *chargeMove) uuid.UUID { return m.owner }},
		{"no copy holds its log", func(m *chargeMove) membership.MirrorPosition { return m.copyOfPrevious(6) }, func(m *chargeMove) uuid.UUID { return m.previous }},
	} {
		t.Run(tc.what, func(t *testing.T) {
			m := newChargeMove(t)
			m.fake.Advance(placement.MoveAfter)
			hearCopies(m.core, m.fake, m.whole, tc.other(m))
			hearCopies(m.core, m.fake, m.previous, m.copyOfPrevious(3))
			placeNow(t, m.core)
			if r, want := clusterFoldersOf(t, m.core, "db"), (records.ClusterFolders{Name: "db", Owner: m.whole, Generation: 3, Previous: tc.previous(m)}); r != want {
				t.Errorf("the cluster-folders record is %+v, want %+v", r, want)
			}
		})
	}
}

// A copy in charge started in charge once any node's copy holds its own
// log of its generation, by the latest heartbeats: its own copy, or
// another's; not a log of an older generation, nor another node's, nor
// one not yet begun, nor another container's.
func TestStartedInCharge(t *testing.T) {
	hub, nuc := uuid.New(), uuid.New()
	r := records.ClusterFolders{Name: "db", Owner: hub, Generation: 3, Previous: nuc}
	at := func(folder string, owner uuid.UUID, generation, logNumber uint64) membership.MirrorPosition {
		return membership.MirrorPosition{Container: "db", Folder: folder, Owner: owner, Generation: generation, LogNumber: logNumber, Applied: 4}
	}
	for _, tc := range []struct {
		what      string
		positions map[uuid.UUID][]membership.MirrorPosition
		want      bool
	}{
		{"its own log of its generation", map[uuid.UUID][]membership.MirrorPosition{hub: {at("/data", hub, 3, 2)}}, true},
		{"another copy of its log", map[uuid.UUID][]membership.MirrorPosition{nuc: {at("/config", hub, 3, 1)}}, true},
		{"no copies reported", nil, false},
		{"the previous one's log", map[uuid.UUID][]membership.MirrorPosition{hub: {at("/data", nuc, 2, 1)}, nuc: {at("/data", nuc, 2, 1)}}, false},
		{"its own log of an older generation", map[uuid.UUID][]membership.MirrorPosition{hub: {at("/data", hub, 1, 1)}}, false},
		{"no log begun", map[uuid.UUID][]membership.MirrorPosition{hub: {at("/data", hub, 3, 0)}}, false},
		{"another container's", map[uuid.UUID][]membership.MirrorPosition{nuc: {{Container: "web", Folder: "/data", Owner: hub, Generation: 3, LogNumber: 1}}}, false},
	} {
		if got := startedInCharge(r, tc.positions); got != tc.want {
			t.Errorf("%s: started %v, want %v", tc.what, got, tc.want)
		}
	}
}

// clusterFoldersServices is the services' ServicesService, as a test serves it:
// it keeps each SetClusterFolders, and answers Status with positions.
type clusterFoldersServices struct {
	pbconnect.UnimplementedServicesServiceHandler

	failing atomic.Bool // SetClusterFolders fails

	mu        sync.Mutex
	told      []*pb.SetClusterFoldersRequest
	positions []*pb.HeartbeatMirror
}

func (f *clusterFoldersServices) Status(context.Context, *pb.ServicesStatusRequest) (*pb.ServicesStatusResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &pb.ServicesStatusResponse{ImageTag: "0123456789abcdef", Positions: f.positions}, nil
}

func (f *clusterFoldersServices) SetClusterFolders(_ context.Context, req *pb.SetClusterFoldersRequest) (*pb.SetClusterFoldersResponse, error) {
	if f.failing.Load() {
		return nil, connect.NewError(connect.CodeInternal, "services: SetClusterFolders failed")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.told = append(f.told, req)
	return &pb.SetClusterFoldersResponse{}, nil
}

// last returns the last SetClusterFolders the services took, failing the test if
// none came.
func (f *clusterFoldersServices) last(t *testing.T) *pb.SetClusterFoldersRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.told) == 0 {
		t.Fatal("the services were told no Cluster folder")
	}
	return f.told[len(f.told)-1]
}

// serveClusterFoldersServices has f answer every call to core's services.
func serveClusterFoldersServices(t *testing.T, core *Core, f *clusterFoldersServices) {
	t.Helper()
	rpc := connect.NewServer()
	pbconnect.RegisterServicesServiceHandler(rpc, f)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	core.cfg.Services.(*servicestest.Supervisor).Serve(t, mux)
}

// The feed's rounds that fail before the services first answer, as while
// their container starts, are logged at Info; once they have answered, a
// round that fails is a warning.
func TestClusterFoldersFeedWarnsOnlyOnceTheServicesAnswered(t *testing.T) {
	core, lines := newLoggingCore(t, t.TempDir(), clock.NewFake(start))
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	lines.Take()
	var got []string
	logged := func(want string) func() bool {
		return func() bool {
			got = append(got, lines.Take()...)
			return slices.ContainsFunc(got, func(line string) bool { return strings.HasPrefix(line, want) })
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- core.runClusterFoldersFeed(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("the feed = %v once its context ended, want nil", err)
		}
	})
	waitUntil(t, "the feed logs that the services don't answer yet", logged("INFO the services don't answer yet"))

	services := &clusterFoldersServices{}
	serveClusterFoldersServices(t, core, services)
	core.wakeClusterFoldersFeed()
	waitUntil(t, "the services are told the Cluster folders", func() bool {
		services.mu.Lock()
		defer services.mu.Unlock()
		return len(services.told) > 0
	})
	services.failing.Store(true)
	core.wakeClusterFoldersFeed()
	waitUntil(t, "the feed warns that telling the services failed", logged("WARN telling the services the Cluster folders failed"))
	if slices.ContainsFunc(got, func(line string) bool {
		return strings.HasPrefix(line, "WARN") && !strings.HasPrefix(line, "WARN telling the services")
	}) {
		t.Errorf("the feed logged %q, want no other warning", got)
	}
}

// The node's heartbeats say how long its services haven't answered its
// daemon: since the feed began asking them, while they never have; since
// their last answer once they have; and nothing while the feed doesn't
// run, as on a worker. Only elapsed time counts: a jump of the wall clock,
// either way, doesn't change it.
func TestHeartbeatSaysHowLongTheServicesAreSilent(t *testing.T) {
	fake := clock.NewFake(start)
	core, lines := newLoggingCore(t, t.TempDir(), fake)
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	silent := func() time.Duration { return core.SelfReport().ServicesSilentFor }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- core.runClusterFoldersFeed(ctx) }()
	waitUntil(t, "a round of the feed fails", func() bool {
		return slices.ContainsFunc(lines.Take(), func(line string) bool { return strings.HasPrefix(line, "INFO the services don't answer yet") })
	})
	fake.Advance(time.Minute)
	if got := silent(); got != time.Minute {
		t.Errorf("a minute after the feed began, with no answer, the report says the services are silent for %v, want 1m0s", got)
	}

	services := &clusterFoldersServices{}
	serveClusterFoldersServices(t, core, services)
	core.wakeClusterFoldersFeed()
	waitUntil(t, "the report says the services answer", func() bool { return silent() == 0 })
	// The minute called for a round too: once one fails, no answer is to come.
	services.failing.Store(true)
	core.wakeClusterFoldersFeed()
	waitUntil(t, "a round of the feed fails again", func() bool {
		return slices.ContainsFunc(lines.Take(), func(line string) bool { return strings.HasPrefix(line, "WARN telling the services") })
	})
	fake.Advance(time.Second)
	if got := silent(); got != time.Second {
		t.Errorf("a second after their last answer, the report says the services are silent for %v, want 1s", got)
	}
	fake.Set(fake.Now().Add(-20 * time.Minute))
	if got := silent(); got != time.Second {
		t.Errorf("with the wall clock set 20 minutes back, the report says the services are silent for %v, want 1s", got)
	}
	fake.Set(fake.Now().Add(24 * time.Hour))
	if got := silent(); got != time.Second {
		t.Errorf("with the wall clock set a day ahead, the report says the services are silent for %v, want 1s", got)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := silent(); got != 0 {
		t.Errorf("with the feed ended, the report says the services are silent for %v, want nothing", got)
	}
}

// The node's heartbeats carry how far the copies in its services have
// come, as their Status answers, every field of each.
func TestHeartbeatCarriesTheServicesPositions(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	hub := addLeaderEligible(t, core, "hub1")
	services := &clusterFoldersServices{positions: []*pb.HeartbeatMirror{
		{Container: "db", Folder: "/config", OwnerId: core.ID().String(), Generation: 3, LogNumber: 2, Applied: 42, NotSynced: true},
		{Container: "db", Folder: "/data", OwnerId: hub.String(), Generation: 3, LogNumber: 1, Applied: 7, Differs: true, CatchingUp: true},
		{Container: "web", Folder: "/media"},
	}}
	serveClusterFoldersServices(t, core, services)
	if err := core.feedServices(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := []membership.MirrorPosition{
		{Container: "db", Folder: "/config", Owner: core.ID(), Generation: 3, LogNumber: 2, Applied: 42, NotSynced: true},
		{Container: "db", Folder: "/data", Owner: hub, Generation: 3, LogNumber: 1, Applied: 7, Differs: true, CatchingUp: true},
		{Container: "web", Folder: "/media"},
	}
	if got := core.SelfReport().Mirrors; !slices.Equal(got, want) {
		t.Errorf("the report's mirrors %+v, want %+v", got, want)
	}
}

// The daemon tells its services every Cluster folder of the cluster, from
// the records: each copied on every leader-eligible node, with the copy in
// charge, its generation and the one before, as the cluster-folders record names
// them; the nodes its container is assigned to as the callers; and the
// container's creation. The system folders are among them, the
// registry's, the KV's and the logs', as the leader put them in charge,
// with no callers, each created at its fixed time (records.SystemFolders).
// The creations of containers removed with their data are erased.
func TestServicesAreToldTheClusterFolders(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	hub := addLeaderEligible(t, core, "hub1")
	worker := addWorker(t, core, "pi-garage")
	hear(core, fake, worker)
	hear(core, fake, hub)
	writeWorkload(t, core, "db", containerFile(busybox, "Copies=1", nodesLine(worker), "ClusterFolder=/data", "ClusterFolder=/config"))
	placeNow(t, core)
	writeClusterFolders(t, core, records.ClusterFolders{Name: "db", Owner: hub, Generation: 2, Previous: core.ID()})
	erased := start.Add(-time.Hour)
	writeErase(t, core, "web", erased)
	services := &clusterFoldersServices{}
	serveClusterFoldersServices(t, core, services)
	if err := core.feedServices(t.Context()); err != nil {
		t.Fatal(err)
	}

	created := timestamppb.New(workloadNamed(t, core, "db").Created)
	copies := []string{core.ID().String(), hub.String()}
	slices.Sort(copies)
	folder := func(path string) *pb.ServicesClusterFolder {
		return &pb.ServicesClusterFolder{
			Container: "db", Path: path, ShareId: records.ClusterShareID("db", path).String(), Owner: hub.String(), Generation: 2,
			Previous: core.ID().String(), Copies: copies, Callers: []string{worker.String()}, Created: created,
		}
	}
	registry := clusterFoldersOf(t, core, records.RegistryName)
	images := &pb.ServicesClusterFolder{
		Container: records.RegistryName, Path: records.RegistryFolder, ShareId: records.ClusterShareID(records.RegistryName, records.RegistryFolder).String(),
		Owner: registry.Owner.String(), Generation: 1, Copies: copies, Created: timestamppb.New(records.RegistryCreated),
	}
	kv := clusterFoldersOf(t, core, records.KVName)
	values := &pb.ServicesClusterFolder{
		Container: records.KVName, Path: records.KVFolder, ShareId: records.ClusterShareID(records.KVName, records.KVFolder).String(),
		Owner: kv.Owner.String(), Generation: 1, Copies: copies, Created: timestamppb.New(records.KVCreated),
	}
	logs := clusterFoldersOf(t, core, records.LogsName)
	lines := &pb.ServicesClusterFolder{
		Container: records.LogsName, Path: records.LogsFolder, ShareId: records.ClusterShareID(records.LogsName, records.LogsFolder).String(),
		Owner: logs.Owner.String(), Generation: 1, Copies: copies, Created: timestamppb.New(records.LogsCreated),
	}
	recipes := clusterFoldersOf(t, core, records.RecipesName)
	repositories := &pb.ServicesClusterFolder{
		Container: records.RecipesName, Path: records.RecipesFolder, ShareId: records.ClusterShareID(records.RecipesName, records.RecipesFolder).String(),
		Owner: recipes.Owner.String(), Generation: 1, Copies: copies, Created: timestamppb.New(records.RecipesCreated),
	}
	want := &pb.SetClusterFoldersRequest{
		SelfNode: core.ID().String(),
		Folders:  []*pb.ServicesClusterFolder{folder("/config"), folder("/data"), images, values, lines, repositories},
		Erased:   []*pb.ServicesErased{{Container: "web", Created: timestamppb.New(erased)}},
	}
	if got := services.last(t); !proto.Equal(got, want) {
		t.Errorf("the services were told %v, want %v", got, want)
	}
}

// The services are told the images of the cluster's registry that containers
// run by their digest or can go back to, by a pin that counts, or by the file,
// and those that an update under way downloads.
// A digest that the registry can't hold isn't told, as the services would
// refuse the call.
func TestServicesAreToldThePinnedImages(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	digest := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }
	const app = "registry.homestead.internal/team/app"
	write := func(name, image string, pin *pb.ImagePin) {
		t.Helper()
		writeWorkload(t, core, name, []byte("[Container]\nImage="+image+"\n"))
		w := workloadNamed(t, core, name)
		value, err := w.WithRun(func(rec *pb.WorkloadRecord) error {
			rec.Pin = pin
			rec.Stopped = true
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := core.Write(records.WorkloadKey(name), value); err != nil {
			t.Fatal(err)
		}
	}
	write("app1", app+":latest", &pb.ImagePin{Image: app + ":latest", Digest: digest("b"), Previous: digest("a")})
	write("app2", app+":latest", &pb.ImagePin{Image: app + ":latest", Digest: digest("b")})
	write("app3", app+":2", &pb.ImagePin{Image: app + ":1", Digest: digest("c")}) // the pin doesn't count
	write("app4", app+"@"+digest("d"), nil)
	write("app5", app+"@sha256:ab", nil)
	write("app6", "registry.example.com/team/app:1", &pb.ImagePin{Image: "registry.example.com/team/app:1", Digest: digest("e")})
	// An update of app2 downloads f; one of app7, which is no container, counts
	// for nothing.
	downloads := func(name string, created time.Time, digest string) {
		t.Helper()
		state := records.ImageState{Name: name, Rec: &pb.ImageStateRecord{
			Created: timestamppb.New(created), Image: app + ":latest",
			Change: &pb.ImageChange{State: pb.ImageChange_STATE_DOWNLOADING}, Downloads: app + "@" + digest,
		}}
		rec, err := state.Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := core.Write(rec.Key, rec.Value); err != nil {
			t.Fatal(err)
		}
	}
	downloads("app2", workloadNamed(t, core, "app2").Created, digest("f"))
	downloads("app7", start, digest("9"))
	services := &clusterFoldersServices{}
	serveClusterFoldersServices(t, core, services)
	if err := core.feedServices(t.Context()); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range services.last(t).GetPinnedImages() {
		got = append(got, p.GetRepository()+"@"+p.GetDigest())
	}
	if want := []string{"team/app@" + digest("a"), "team/app@" + digest("b"), "team/app@" + digest("d"), "team/app@" + digest("f")}; !slices.Equal(got, want) {
		t.Errorf("the services were told the pinned images %q, want %q", got, want)
	}
}

// A Cluster folder whose copy in charge the records name on a node that
// keeps no copy, as one made a worker since, isn't told the services,
// which would refuse it: the leader moves its charge first. Nor is one
// whose container the leader hasn't given a copy in charge yet.
func TestServicesAreToldOnlyFoldersWithACopyInCharge(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	worker := addWorker(t, core, "pi-garage")
	writeWorkload(t, core, "db", containerFile(busybox, "Copies=1", "ClusterFolder=/data"))
	writeWorkload(t, core, "web", containerFile(busybox, "Copies=1", "ClusterFolder=/data"))
	writeClusterFolders(t, core, records.ClusterFolders{Name: "db", Owner: worker, Generation: 1})
	services := &clusterFoldersServices{}
	serveClusterFoldersServices(t, core, services)
	if err := core.feedServices(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := services.last(t).GetFolders(); len(got) != 0 {
		t.Errorf("the services were told %v, want no folder", got)
	}
}

// The copy in charge before the current one is gone, as the services are
// told it, by the cluster's view, as placement counts a node a copy moves
// from: removed, or disconnected for MoveAfter since its latest heartbeat,
// or since this node started, if none has come; once its services haven't
// answered for MoveAfter, connected as it is; and once it keeps no copy,
// as a node made a worker, whose services are removed. This node itself,
// whose services answer, is never gone.
func TestPreviousCopyInChargeIsGoneByTheClustersView(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	hub, gone, worker := addLeaderEligible(t, core, "hub1"), uuid.New(), addWorker(t, core, "pi-garage")
	putNode(t, core, recordstest.Node(t, gone, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL))
	writeWorkload(t, core, "db", containerFile(busybox, "Copies=1", "ClusterFolder=/data"))
	services := &clusterFoldersServices{}
	serveClusterFoldersServices(t, core, services)
	previousGone := func(previous uuid.UUID) bool {
		t.Helper()
		writeClusterFolders(t, core, records.ClusterFolders{Name: "db", Owner: core.ID(), Generation: 2, Previous: previous})
		if err := core.feedServices(t.Context()); err != nil {
			t.Fatal(err)
		}
		folders := services.last(t).GetFolders()
		if len(folders) != 1 || folders[0].GetPrevious() != previous.String() {
			t.Fatalf("the services were told %v, want db's /data, after node %s", folders, previous)
		}
		return folders[0].GetPreviousGone()
	}
	if !previousGone(gone) {
		t.Error("a removed previous copy in charge isn't gone")
	}
	if !previousGone(worker) {
		t.Error("a previous copy in charge on a worker isn't gone")
	}
	for _, step := range []struct {
		what    string
		advance time.Duration
		hear    bool
		gone    bool
	}{
		{"never heard from, as this node starts", 0, false, false},
		{"never heard from, for MoveAfter", placement.MoveAfter, false, true},
		{"heard from", 0, true, false},
		{"not heard from, for less than MoveAfter", placement.MoveAfter - time.Second, false, false},
		{"not heard from, for MoveAfter", time.Second, false, true},
	} {
		fake.Advance(step.advance)
		if step.hear {
			hear(core, fake, hub)
		}
		if got := previousGone(hub); got != step.gone {
			t.Errorf("%s: hub1 gone %v, want %v", step.what, got, step.gone)
		}
	}
	for _, step := range []struct {
		what   string
		silent time.Duration
		gone   bool
	}{
		{"connected, its services silent for less than MoveAfter", placement.MoveAfter - time.Second, false},
		{"connected, its services silent for MoveAfter", placement.MoveAfter, true},
		{"connected, its services answering again", time.Second, false},
	} {
		core.Table().Observe(membership.Heartbeat{From: hub, Report: membership.Report{Tier: 3, ServicesSilentFor: step.silent}, Wall: fake.Now()})
		if got := previousGone(hub); got != step.gone {
			t.Errorf("%s: hub1 gone %v, want %v", step.what, got, step.gone)
		}
	}
	writeClusterFolders(t, core, records.ClusterFolders{Name: "db", Owner: hub, Generation: 3, Previous: core.ID()})
	if err := core.feedServices(t.Context()); err != nil {
		t.Fatal(err)
	}
	if folders := services.last(t).GetFolders(); len(folders) != 1 || folders[0].GetPrevious() != core.ID().String() || folders[0].GetPreviousGone() {
		t.Errorf("with this node the previous copy in charge, a member for %v, the services were told %v, want it not gone", fake.Now().Sub(start), folders)
	}
}

// workloadNamed returns the workload record of the container name in
// core's store, which must hold one.
func workloadNamed(t *testing.T, core *Core, name string) records.Workload {
	t.Helper()
	ws, err := records.Workloads(core.Store())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(ws, func(w records.Workload) bool { return w.Name == name })
	if i < 0 {
		t.Fatalf("the store holds no workload record of %s", name)
	}
	return ws[i]
}

// A container's Cluster folders are mounted wherever it runs, each a share
// of its own, from the copy in charge, at its node's address, with the
// generation of its cluster-folders record: this node's own port for a copy in
// charge here. A container with no cluster-folders record yet, or whose copy in
// charge is on a node with no address known, waits.
func TestMountReachesClusterFoldersAtTheirCopyInCharge(t *testing.T) {
	fake := clock.NewFake(start)
	core, dir := folderCore(t, fake)
	hub, away := addLeaderEligible(t, core, "hub1"), addLeaderEligible(t, core, "nuc-office")
	if err := core.table.Hint(membership.PeerAddr{ID: hub, Addr: "hub1.local:7443"}); err != nil {
		t.Fatal(err)
	}
	core.setPortAddr(7443)
	f := &fakeStorageClient{statuses: map[string]*pb.StorageMountStatus{
		"db":  {State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY, ReadySince: timestamppb.New(start)},
		"web": {State: pb.StorageMountState_STORAGE_MOUNT_STATE_READY, ReadySince: timestamppb.New(start)},
	}}
	serveStorageClient(t, dir, f)
	core.folders.setClusterFolders([]records.ClusterFolders{
		{Name: "db", Owner: hub, Generation: 2, Previous: core.ID()},
		{Name: "web", Owner: core.ID(), Generation: 1},
		{Name: "app1", Owner: away, Generation: 1},
	})
	spec := func(name string) workload.Spec {
		return workload.Spec{Name: name, Quadlet: []byte("[Container]\nImage=" + busybox + "\n"), Cluster: []string{"/data"}, Created: start}
	}
	got, err := core.folders.Mount(t.Context(), []workload.Spec{spec("app1"), spec("db"), spec("mediaserver"), spec("web")})
	if err != nil {
		t.Fatal(err)
	}
	if !got["db"].Ready || !got["web"].Ready || got["mediaserver"].Detail != waitsCluster || got["app1"].Detail != "nuc-office is offline" {
		t.Errorf("states %+v, want db and web ready, mediaserver waiting for its Cluster folders, app1 for nuc-office", got)
	}
	share := func(name, node, nodeName, addr string, generation uint64) *pb.StorageFolder {
		return &pb.StorageFolder{Path: "/data", Share: &pb.StorageShare{
			Id: records.ClusterShareID(name, "/data").String(), Name: "/data", NodeId: node, NodeName: nodeName,
			At: &pb.StorageShare_Address{Address: addr}, Generation: generation,
		}}
	}
	want := []*pb.StorageMount{
		{Container: "db", Cluster: []*pb.StorageFolder{share("db", hub.String(), "hub1", "hub1.local:7443", 2)}},
		{Container: "web", Cluster: []*pb.StorageFolder{share("web", core.ID().String(), "first", "127.0.0.1:7443", 1)}},
	}
	if mounts := f.syncs[len(f.syncs)-1]; !slices.EqualFunc(mounts, want, func(a, b *pb.StorageMount) bool { return proto.Equal(a, b) }) {
		t.Errorf("the storage-client was asked for %v, want %v", mounts, want)
	}
}
