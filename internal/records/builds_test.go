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
	if got := records.BuildArches(nodes, 0); !slices.Equal(got, []string{"amd64", "arm64"}) {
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
	if got, ok := records.BuildNode(nodes, "", id(ranked), []uuid.UUID{id(builder)}); !ok || got != id(ranked) {
		t.Errorf("BuildNode of any type = %v, %v; want this node", got, ok)
	}
	if got, ok := records.BuildNode(nodes, "", id(off), []uuid.UUID{id(worker), id(builder)}); !ok || got != id(builder) {
		t.Errorf("BuildNode of any type = %v, %v; want the connected build machine", got, ok)
	}
}

// From CrossBuildLevel an image is built for every approved Linux machine,
// as long as some machine builds. A Mac counts only if it builds, as it does
// below that level.
func TestBuildArches(t *testing.T) {
	node := func(os, arch string, state pb.NodeState, builds bool) *pb.NodeRecord {
		return &pb.NodeRecord{State: state, Facts: &pb.Facts{Os: os, Arch: arch}, Builds: &builds}
	}
	const approved, pending = pb.NodeState_NODE_STATE_APPROVED, pb.NodeState_NODE_STATE_PENDING
	builder := node("linux", "arm64", approved, true)
	for name, c := range map[string]struct {
		others       []*pb.NodeRecord
		below, above []string
	}{
		"a Linux machine that doesn't build": {[]*pb.NodeRecord{node("linux", "amd64", approved, false)}, []string{"arm64"}, []string{"amd64", "arm64"}},
		"a Linux machine not approved":       {[]*pb.NodeRecord{node("linux", "amd64", pending, false)}, []string{"arm64"}, []string{"arm64"}},
		"a Mac that doesn't build":           {[]*pb.NodeRecord{node("darwin", "amd64", approved, false)}, []string{"arm64"}, []string{"arm64"}},
		"a Mac that builds":                  {[]*pb.NodeRecord{node("darwin", "amd64", approved, true)}, []string{"amd64", "arm64"}, []string{"amd64", "arm64"}},
	} {
		nodes := append(c.others, builder)
		if got := records.BuildArches(nodes, records.CrossBuildLevel-1); !slices.Equal(got, c.below) {
			t.Errorf("%s: BuildArches below the level = %v, want %v", name, got, c.below)
		}
		if got := records.BuildArches(nodes, records.CrossBuildLevel); !slices.Equal(got, c.above) {
			t.Errorf("%s: BuildArches = %v, want %v", name, got, c.above)
		}
	}
	if got := records.BuildArches([]*pb.NodeRecord{node("linux", "amd64", approved, false)}, records.CrossBuildLevel); len(got) != 0 {
		t.Errorf("BuildArches with no build machine = %v, want none", got)
	}
}
