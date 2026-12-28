package records_test

import (
	"slices"
	"testing"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
)

// A node builds as it was set, and otherwise if it is leader-eligible; the
// node that builds for a CPU type is this one, or a connected one.
func TestBuildMachines(t *testing.T) {
	node := func(priority pb.Priority, arch string, builds *bool) *pb.NodeRecord {
		return &pb.NodeRecord{Id: uuid.NewString(), State: pb.NodeState_NODE_STATE_APPROVED, Priority: priority, Facts: &pb.Facts{Arch: arch}, Builds: builds}
	}
	ranked := node(pb.Priority_PRIORITY_NORMAL, "arm64", nil)
	worker := node(pb.Priority_PRIORITY_NEVER, "riscv64", nil)
	builder := node(pb.Priority_PRIORITY_NEVER, "amd64", new(true))
	off := node(pb.Priority_PRIORITY_PREFER, "arm64", new(false))
	nodes := []*pb.NodeRecord{ranked, worker, builder, off}
	for n, want := range map[*pb.NodeRecord]bool{ranked: true, worker: false, builder: true, off: false} {
		if got := records.Builds(n); got != want {
			t.Errorf("Builds(%v) = %v, want %v", n, got, want)
		}
	}
	if got := records.BuildArches(nodes); !slices.Equal(got, []string{"amd64", "arm64"}) {
		t.Errorf("BuildArches = %v", got)
	}
	id := func(n *pb.NodeRecord) uuid.UUID { return uuid.MustParse(n.GetId()) }
	if got, ok := records.BuildNode(nodes, "amd64", id(ranked), []uuid.UUID{id(builder)}); !ok || got != id(builder) {
		t.Errorf("BuildNode of amd64 = %v, %v; want the worker set to build", got, ok)
	}
	if _, ok := records.BuildNode(nodes, "amd64", id(ranked), nil); ok {
		t.Error("BuildNode of amd64 picked a node that isn't connected")
	}
	if got, ok := records.BuildNode(nodes, "arm64", id(off), []uuid.UUID{id(ranked)}); !ok || got != id(ranked) {
		t.Errorf("BuildNode of arm64 = %v, %v; want the node that builds, not the one set not to", got, ok)
	}
}
