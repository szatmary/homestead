package daemon

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/api"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/placement"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/store"
)

// reports has core hear a heartbeat of node id, whose build understands
// level.
func reports(t *testing.T, core *Core, c clock.Clock, id uuid.UUID, level uint32) {
	t.Helper()
	hb := membership.Heartbeat{From: id, Wall: c.Now(), Report: membership.Report{Tier: 2, Version: testVersion, DataLevel: level}}
	core.Table().Observe(hb)
}

// keepLevel runs core's housekeeping of the data level, and returns the
// cluster's level after it.
func keepLevel(t *testing.T, core *Core) uint32 {
	t.Helper()
	if err := core.keepLevel(core.Store()); err != nil {
		t.Fatal(err)
	}
	level, err := records.ClusterLevel(core.Store())
	if err != nil {
		t.Fatal(err)
	}
	return level
}

// recordedLevel returns the data level that core's record of node id holds.
func recordedLevel(t *testing.T, core *Core, id uuid.UUID) uint32 {
	t.Helper()
	rec, ok, err := records.Node(core.Store(), id)
	if err != nil || !ok {
		t.Fatalf("the record of node %s: %v, %v", id, ok, err)
	}
	return rec.GetDataLevel()
}

// The leader records the release each member reports, as plain text whatever
// it is, and keeps that of one that is off.
func TestLeaderRecordsReleases(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	peer, silent := approve(t, core, pb.NodeState_NODE_STATE_APPROVED), approve(t, core, pb.NodeState_NODE_STATE_APPROVED)
	recorded := func(id uuid.UUID) string {
		rec, ok, err := records.Node(core.Store(), id)
		if err != nil || !ok {
			t.Fatalf("the record of node %s: %v, %v", id, ok, err)
		}
		return rec.GetVersion()
	}
	report := func(version string) {
		core.Table().Observe(membership.Heartbeat{From: peer.ID, Wall: fake.Now(), Report: membership.Report{Tier: 2, Version: version, DataLevel: 1}})
		keepLevel(t, core)
	}
	report("v0.1.0")
	for id, want := range map[uuid.UUID]string{core.ID(): testVersion, peer.ID: "v0.1.0", silent.ID: ""} {
		if got := recorded(id); got != want {
			t.Errorf("the record of %s holds the release %q, want %q", id, got, want)
		}
	}
	report("v0.2.0\x1b[2J")
	if got := recorded(peer.ID); got != "v0.2.0[2J" {
		t.Errorf("the record holds %q", got)
	}
	fake.Advance(membership.DownAfter + time.Second)
	keepLevel(t, core)
	if got := recorded(peer.ID); got != "v0.2.0[2J" {
		t.Errorf("once it is off, the record holds %q", got)
	}
}

// The leader records the level each member reports, and raises the cluster's
// once every member, those switched off included, has reported it. It never
// lowers it: a member set back to an older release is a failure of the
// Doctor's instead.
func TestLeaderRaisesTheDataLevel(t *testing.T) {
	fake := clock.NewFake(start)
	core, dir := bootstrapped(t, fake)
	peer, silent := approve(t, core, pb.NodeState_NODE_STATE_APPROVED), approve(t, core, pb.NodeState_NODE_STATE_APPROVED)
	approve(t, core, pb.NodeState_NODE_STATE_PENDING) // no member yet

	reports(t, core, fake, peer.ID, 1)
	if level := keepLevel(t, core); level != 0 {
		t.Fatalf("the cluster is at level %d while a member that is off has reported none, want 0", level)
	}
	if got := recordedLevel(t, core, peer.ID); got != 1 {
		t.Errorf("the record of a member that reports level 1 holds %d", got)
	}
	want := doctor.Check{Name: "Releases", Found: "older release on peer", Fix: "turn on or remove peer", Contained: true}
	if got := releasesRow(core); got == nil || !got.Equal(want) {
		t.Errorf("the Doctor's row is %+v, want the failure %+v", got, want)
	}

	reports(t, core, fake, silent.ID, 1)
	if level := keepLevel(t, core); level != 1 {
		t.Fatalf("the cluster is at level %d once every member reported 1, want 1", level)
	}
	if got := releasesRow(core); got != nil {
		t.Errorf("the Doctor's row is %+v with every member updated, want none", got)
	}
	if local, err := nodefiles.LoadLocal(dir); err != nil || local.DataLevel != 1 {
		t.Errorf("node.json holds level %d (%v), want 1", local.DataLevel, err)
	}

	want.Fix = "update peer"
	reports(t, core, fake, peer.ID, 0)
	if level := keepLevel(t, core); level != 1 {
		t.Errorf("the cluster went from level 1 to %d", level)
	}
	if got := releasesRow(core); got == nil || !got.Equal(want) {
		t.Errorf("the Doctor's row is %+v, want the failure %+v", got, want)
	}
	if _, blocked := doctor.Blocking(core.SelfReport().Checks); blocked {
		t.Error("another member's older release keeps the leader from running containers")
	}
}

// A member that reports a lower level than its record holds keeps the cluster's
// level down: a merge can bring back the level it had before it was set back to
// an older release, just as the leader is about to raise the cluster's.
func TestReportedLevelHoldsTheClustersBack(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	peer := approve(t, core, pb.NodeState_NODE_STATE_APPROVED)
	for _, id := range []uuid.UUID{core.ID(), peer.ID} {
		if err := core.UpdateNode(id, func(rec *pb.NodeRecord) (*pb.NodeRecord, error) {
			rec.DataLevel = 1
			return rec, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	raised := func() uint32 {
		t.Helper()
		if err := core.raiseLevel(); err != nil {
			t.Fatal(err)
		}
		level, err := records.ClusterLevel(core.Store())
		if err != nil {
			t.Fatal(err)
		}
		return level
	}
	reports(t, core, fake, peer.ID, 0)
	if level := raised(); level != 0 {
		t.Fatalf("the cluster is at level %d while a member reports 0, want 0", level)
	}
	reports(t, core, fake, peer.ID, 1)
	if level := raised(); level != 1 {
		t.Errorf("the cluster is at level %d once every member reports 1, want 1", level)
	}
}

// While an update runs, a member on an older release is what it is there for, and
// a note. One that stopped is a failure, until every member is on its release.
func TestDoctorOnAnUpdate(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	peer := approve(t, core, pb.NodeState_NODE_STATE_APPROVED)
	if err := core.UpdateNode(peer.ID, func(rec *pb.NodeRecord) (*pb.NodeRecord, error) {
		rec.Priority = pb.Priority_PRIORITY_NEVER
		return rec, nil
	}); err != nil {
		t.Fatal(err)
	}
	reports(t, core, fake, peer.ID, 1)
	keepLevel(t, core)
	want := func(want *doctor.Check) {
		t.Helper()
		keepLevel(t, core)
		if got := releasesRow(core); (got == nil) != (want == nil) || got != nil && !got.Equal(*want) {
			t.Errorf("the Doctor's row is %+v, want %+v", got, want)
		}
	}
	update := func(state pb.UpdateState, reason string) {
		t.Helper()
		rec, err := records.RecordOfUpdate(&pb.UpdateRecord{Version: "v9.0.0", State: state, Reason: reason, Started: timestamppb.New(fake.Now()),
			Nodes: []*pb.NodeUpdate{{Id: peer.ID.String(), State: pb.NodeUpdateState_NODE_UPDATE_STATE_WAITING}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := core.Write(rec.Key, rec.Value); err != nil {
			t.Fatal(err)
		}
	}
	want(nil)
	update(pb.UpdateState_UPDATE_STATE_RUNNING, "")
	want(nil)
	update(pb.UpdateState_UPDATE_STATE_STOPPED, "peer: disk full")
	want(&doctor.Check{Name: "Releases", Found: "update to v9.0.0 stopped: peer: disk full", Fix: "update again", Contained: true})
	core.Table().Observe(membership.Heartbeat{From: peer.ID, Wall: fake.Now(), Report: membership.Report{Tier: 2, Version: "v9.0.0", DataLevel: 1}})
	want(nil)
}

// The Doctor's row is of the first there is to say, with a fix that can be
// followed: a member that is off is turned on or removed, not updated.
func TestReleasesRow(t *testing.T) {
	member := func(name string, level uint32) *pb.NodeRecord {
		return &pb.NodeRecord{Id: name, Name: name, State: pb.NodeState_NODE_STATE_APPROVED, DataLevel: level}
	}
	failed := api.DoctorsUpdate{Stopped: "v9.0.0 stopped: node-a: disk full"}
	byHand := api.DoctorsUpdate{Stopped: "v9.0.0 stopped by hand", ByHand: true}
	on := map[string]bool{"node-a": true, "node-b": true}
	for name, tc := range map[string]struct {
		nodes      []*pb.NodeRecord
		last       api.DoctorsUpdate
		found, fix string // found is empty for no row
		note       bool
	}{
		"nothing":             {[]*pb.NodeRecord{member("node-a", 1)}, api.DoctorsUpdate{}, "", "", false},
		"one below the level": {[]*pb.NodeRecord{member("node-a", 0)}, failed, "older release on node-a", "update node-a", false},
		"those off as well": {[]*pb.NodeRecord{member("node-a", 0), member("node-c", 0), member("node-b", 0), member("node-d", 0)}, api.DoctorsUpdate{},
			"older release on node-a, node-c, node-b, node-d", "update node-a, node-b; turn on or remove node-c, node-d", false},
		"a failed update":              {[]*pb.NodeRecord{member("node-a", 1)}, failed, "update to " + failed.Stopped, "update again", false},
		"one that holds back":          {[]*pb.NodeRecord{member("node-c", 1)}, api.DoctorsUpdate{}, "older release on node-c", "turn on or remove node-c", false},
		"one that is being updated":    {[]*pb.NodeRecord{member("node-a", 1)}, api.DoctorsUpdate{Running: true}, "older release on node-a", "update node-a", true},
		"stopped by hand":              {[]*pb.NodeRecord{member("node-a", 2)}, byHand, "update to " + byHand.Stopped, "update again", true},
		"by hand, one that holds back": {[]*pb.NodeRecord{member("node-a", 1)}, byHand, "older release on node-a", "update node-a", false},
	} {
		build := uint32(2)
		if name == "nothing" || name == "a failed update" {
			build = 1
		}
		got := releasesCheckOf(tc.nodes, on, 1, build, tc.last)
		want := doctor.Check{Name: "Releases", Found: tc.found, Fix: tc.fix, Note: tc.note, Contained: true}
		if (got == nil) != (tc.found == "") || got != nil && !got.Equal(want) {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
}

// releasesRow returns the Releases check among those core reports, or nil.
func releasesRow(core *Core) *doctor.Check {
	checks := core.SelfReport().Checks
	i := slices.IndexFunc(checks, func(c doctor.Check) bool { return c.Name == "Releases" })
	if i < 0 {
		return nil
	}
	return &checks[i]
}

// Only the leader records levels, raises the cluster's, and shows the
// Doctor's row.
func TestOnlyTheLeaderRaisesTheDataLevel(t *testing.T) {
	fake := clock.NewFake(start)
	first, dir := bootstrapped(t, fake)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	core := newCore(t, dir, fake) // serves its probation: it doesn't lead
	if err := core.keepLevel(core.Store()); !errors.Is(err, ErrNoLeader) {
		t.Errorf("keepLevel on a node that doesn't lead = %v, want ErrNoLeader", err)
	}
	if level, err := records.ClusterLevel(core.Store()); level != 0 || err != nil {
		t.Errorf("a node that doesn't lead raised the level to %d (%v)", level, err)
	}
}

// A write whose kind needs a level that the cluster is not at is refused,
// naming the members to update, with everything written with it. At the
// level, it works.
func TestWriteAboveTheClusterLevelIsRefused(t *testing.T) {
	levelOf = func(kind store.Kind) uint32 {
		if kind == store.KindWorkload {
			return 1
		}
		return 0
	}
	t.Cleanup(func() { levelOf = records.LevelOf })
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	peer := approve(t, core, pb.NodeState_NODE_STATE_APPROVED)
	recs := twoRecords(t)
	write := func() error {
		_, err := core.WriteRecords(func(*store.Store) ([]store.Record, error) { return recs, nil })
		return err
	}
	behind, ok := errors.AsType[*records.LevelError](write())
	if !ok || behind.Need != 1 || !slices.Equal(behind.Behind, []string{"peer"}) {
		t.Errorf("a write above the cluster's level = %+v, want a *records.LevelError naming peer", behind)
	}
	if hasRecord(t, core, recs[0].Key) {
		t.Error("the refused write is in the store")
	}

	reports(t, core, fake, peer.ID, 1)
	if level := keepLevel(t, core); level != 1 {
		t.Fatalf("the cluster is at level %d, want 1", level)
	}
	if err := write(); err != nil {
		t.Errorf("the write at the level: %v", err)
	}
}

// A build whose data level is below the cluster's doesn't start on its
// store, nor as a worker, which holds none: the error names both levels.
func TestOlderBuildRefusesToStart(t *testing.T) {
	fake := clock.NewFake(start)
	first, dir := bootstrapped(t, fake)
	if err := first.Write(store.Key{Kind: store.KindSetting, ID: records.SettingDataLevel}, encode(t, &pb.SettingRecord{Name: records.SettingDataLevel, Value: "1"})); err != nil {
		t.Fatal(err)
	}
	_, workerDir := newWorker(t, first, fake)
	if err := nodefiles.SaveDataLevel(workerDir, 1); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := nodefiles.SaveDataLevel(dir, 0); err != nil { // the store alone says so
		t.Fatal(err)
	}
	for what, d := range map[string]string{"a node that holds a store": dir, "a worker": workerDir} {
		cfg := testConfig(d, fake)
		cfg.DataLevel = 0
		core, err := NewCore(cfg)
		if err == nil {
			core.Close()
			t.Errorf("%s started below the cluster's data level", what)
			continue
		}
		for _, says := range []string{"level 1", "level 0", "update this machine first"} {
			if !strings.Contains(err.Error(), says) {
				t.Errorf("%s: the error %q doesn't say %q", what, err, says)
			}
		}
	}
}

// A worker remembers the cluster's data level: as it starts, before any
// member list, it takes a peer of an older release for one behind, and
// follows it for nothing.
func TestWorkerRemembersTheDataLevel(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	worker, dir := newWorker(t, first, fake)
	if err := worker.setLevel(1); err != nil {
		t.Fatal(err)
	}
	if err := worker.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := newCore(t, dir, fake)
	reports(t, restarted, fake, first.ID(), 0)
	if peer, _, ok := restarted.membersSource(); ok {
		t.Errorf("the worker follows the member list of %s, which is behind", peer)
	}
	reports(t, restarted, fake, first.ID(), 1)
	if peer, _, ok := restarted.membersSource(); !ok || peer != first.ID() {
		t.Errorf("the worker follows %s, %v; want %s, once updated", peer, ok, first.ID())
	}
}

// A node takes in the cluster's level as a member's heartbeat reports it, and
// remembers it; of one above its build's, its build's alone.
func TestNodeHearsTheDataLevel(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	worker, dir := newWorker(t, first, fake)
	reports(t, worker, fake, first.ID(), 0)
	worker.hearLevel(0)
	if _, _, ok := worker.membersSource(); !ok {
		t.Error("the worker follows no member at level 0")
	}
	worker.hearLevel(records.DataLevel + 1)
	if peer, _, ok := worker.membersSource(); ok {
		t.Errorf("the worker follows the member list of %s, which is behind", peer)
	}
	if local, err := nodefiles.LoadLocal(dir); err != nil || local.DataLevel != records.DataLevel {
		t.Errorf("node.json holds level %d (%v), want %d", local.DataLevel, err, records.DataLevel)
	}
}

// For placement, a store holder that is behind is not connected, though it is
// heard; a worker is, as it follows the leader's member list all the same.
func TestStoreHolderBehindIsNotConnectedForPlacement(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	holder, worker := uuid.New(), addWorker(t, core, "worker")
	rec := recordstest.Node(t, holder, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
	rec.Facts = &pb.Facts{Os: "linux", Arch: "arm64"}
	putNode(t, core, rec)
	core.hearLevel(1)
	core.leadingSince = fake.Now()
	fake.Advance(time.Minute)
	reports(t, core, fake, holder, 0)
	reports(t, core, fake, worker, 0)
	nodes, _, err := core.placementNodes(core.Store(), fake.Now())
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[uuid.UUID]placement.Node{holder: {DisconnectedFor: time.Minute}, worker: {Connected: true}} {
		i := slices.IndexFunc(nodes, func(n placement.Node) bool { return n.ID == id })
		if i < 0 || nodes[i].Connected != want.Connected || nodes[i].DisconnectedFor != want.DisconnectedFor {
			t.Errorf("placement takes the nodes for %+v, want %s with %+v", nodes, id, want)
		}
	}
}
