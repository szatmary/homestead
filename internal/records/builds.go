package records

import (
	"slices"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// The build machines: the nodes that build images, whatever their system, as
// a Mac builds in its Podman machine.

// Builds reports whether n, a node record that Check accepts, is a member
// that builds images: as the user set it, and otherwise if it is
// leader-eligible.
func Builds(n *pb.NodeRecord) bool {
	if n.GetState() != pb.NodeState_NODE_STATE_APPROVED {
		return false
	}
	if n.Builds != nil {
		return n.GetBuilds()
	}
	return IsReplicator(n)
}

// CrossBuildLevel is the data level (DataLevel) from which a build machine
// builds for other CPU types than its own. A cross-build writes no new kind
// of record. The level is checked because v0.1.0 and v0.1.1, which are at 0,
// refuse such a build, and a cluster at this level has no such member left to
// update.
const CrossBuildLevel uint32 = 1

// BuildArches returns the CPU types that an image is built for, sorted, each
// once, in a cluster of nodes at data level level: those of the build
// machines, and from CrossBuildLevel those of every approved Linux machine,
// connected or not. There are none if no machine builds.
func BuildArches(nodes []*pb.NodeRecord, level uint32) []string {
	if !slices.ContainsFunc(nodes, Builds) {
		return nil
	}
	var arches []string
	for _, n := range nodes {
		linux := n.GetState() == pb.NodeState_NODE_STATE_APPROVED && n.GetFacts().GetOs() == "linux"
		if Builds(n) || level >= CrossBuildLevel && linux {
			arches = append(arches, n.GetFacts().GetArch())
		}
	}
	slices.Sort(arches)
	return slices.Compact(arches)
}

// BuildNode returns a build machine of the CPU type arch, or of any if arch
// is "", among nodes that is self or one of connected; self, if it is one.
// ok is false if there is none.
func BuildNode(nodes []*pb.NodeRecord, arch string, self uuid.UUID, connected []uuid.UUID) (node uuid.UUID, ok bool) {
	for _, n := range nodes {
		if !Builds(n) || arch != "" && n.GetFacts().GetArch() != arch {
			continue
		}
		// records.Nodes checked that the id is a UUID in canonical form.
		id := uuid.MustParse(n.GetId())
		if id == self {
			return id, true
		}
		if slices.Contains(connected, id) {
			node, ok = id, true
		}
	}
	return node, ok
}
