package daemon

import (
	"errors"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
)

// The leader's sweep deletes the kept lines of each container that no record
// had in two sweeps in a row, though another has its name since: as a split
// heals, the record of a live one may be still to come. It deletes none, and
// begins again, while a node that holds the store is away.
func TestLogSweep(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	logs := serveLogs(t, core)
	writeClusterFolders(t, core, records.ClusterFolders{Name: records.LogsName, Owner: core.ID(), Generation: 1})
	writeWorkload(t, core, "app1", []byte("[Container]\nImage=r.io/x\n")) // its switch is off: its lines stay
	live := ownerOf(t, core, "app1")
	earlier := logOwner("app1", live.GetCreated().AsTime().Add(-time.Nanosecond))
	owners := []*pb.LogOwner{live, earlier, logOwner("app2", start)}
	for _, owner := range owners {
		line := &pb.LogLine{Source: pb.LogSource_LOG_SOURCE_APP, Time: timestamppb.New(start), Text: "one"}
		if _, err := logs.Append(t.Context(), &pb.LogAppendRequest{Owner: owner, NodeId: core.ID().String(), Lines: []*pb.LogLine{line}}); err != nil {
			t.Fatal(err)
		}
	}
	want := func(want ...*pb.LogOwner) {
		t.Helper()
		if got := logs.Owners(); !slices.EqualFunc(got, want, func(a, b *pb.LogOwner) bool { return proto.Equal(a, b) }) {
			t.Fatalf("the owners kept are %v, want %v", got, want)
		}
	}

	peer := approve(t, core, pb.NodeState_NODE_STATE_APPROVED) // a node that holds the store, not heard from
	once := core.newLogSweep().once
	for range 2 {
		if err := once(t.Context()); !errors.Is(err, errStoreNodesAway) {
			t.Fatalf("a sweep while a node that holds the store is away = %v, want errStoreNodesAway", err)
		}
		want(owners...)
	}
	core.Table().Observe(membership.Heartbeat{From: peer.ID, Report: membership.Report{Tier: 2}, Wall: fake.Now()})
	sweep := func() {
		t.Helper()
		if err := once(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	sweep()
	want(owners...)
	writeWorkload(t, core, "app2", []byte("[Container]\nImage=r.io/x\n")) // the split heals
	owners = append(owners, ownerOf(t, core, "app2"))
	line := &pb.LogLine{Source: pb.LogSource_LOG_SOURCE_APP, Time: timestamppb.New(start), Text: "one"}
	if _, err := logs.Append(t.Context(), &pb.LogAppendRequest{Owner: owners[3], NodeId: core.ID().String(), Lines: []*pb.LogLine{line}}); err != nil {
		t.Fatal(err)
	}
	sweep()
	want(live, owners[3])

	logs.SetAway(true)
	if err := once(t.Context()); !errors.Is(err, errLogsUnavailable) {
		t.Errorf("a sweep while the kept logs can't be reached = %v, want errLogsUnavailable", err)
	}
}
