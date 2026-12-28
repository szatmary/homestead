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

// BuildArches returns the CPU types of the build machines among nodes,
// connected or not, sorted, each once.
func BuildArches(nodes []*pb.NodeRecord) []string {
	var arches []string
	for _, n := range nodes {
		if Builds(n) {
			arches = append(arches, n.GetFacts().GetArch())
		}
	}
	slices.Sort(arches)
	return slices.Compact(arches)
}

// BuildNode returns the node that builds for the CPU type arch: a build
// machine among nodes that is self or one of connected; self, if it is one.
// ok is false if there is none.
func BuildNode(nodes []*pb.NodeRecord, arch string, self uuid.UUID, connected []uuid.UUID) (node uuid.UUID, ok bool) {
	for _, n := range nodes {
		if !Builds(n) || n.GetFacts().GetArch() != arch {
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
