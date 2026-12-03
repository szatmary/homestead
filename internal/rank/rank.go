// Package rank orders cluster nodes. The leader is the live, eligible node
// with the lowest Rank: (user priority, capability tier, UUID).
package rank

import (
	"bytes"
	"fmt"

	"github.com/google/uuid"
	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// Capability tier thresholds from the design spec, section 12. They are
// starting values. Memory thresholds are in GiB (n << 30 bytes is n GiB).
const (
	tier1MinCores    = 8
	tier1MinMemBytes = 16 << 30
	tier2MinCores    = 4
	tier2MinMemBytes = 4 << 30
)

// Capability tiers, best first.
const (
	tierStrong  = 1
	tierDecent  = 2
	tierWeak    = 3
	tierBattery = 4
)

// priorityValues maps each ranked user priority to its rank value, best
// first. PriorityValue and UserPriority both read it, so the mapping lives in
// one place.
var priorityValues = []struct {
	priority pb.Priority
	value    int
}{
	{pb.Priority_PRIORITY_PREFER, 1},
	{pb.Priority_PRIORITY_NORMAL, 2},
	{pb.Priority_PRIORITY_AVOID, 3},
}

// TierInput describes the machine facts that determine its capability tier.
type TierInput struct {
	Cores    int
	MemBytes uint64
	Battery  bool
	Wired    bool // the default route is on a wired interface
}

// Tier returns the capability tier (1 best, 4 worst) for a machine.
func Tier(in TierInput) int {
	switch {
	case in.Battery:
		return tierBattery
	case in.Cores >= tier1MinCores && in.MemBytes >= tier1MinMemBytes && in.Wired:
		return tierStrong
	case in.Cores >= tier2MinCores && in.MemBytes >= tier2MinMemBytes:
		return tierDecent
	default:
		return tierWeak
	}
}

// Rank is a node's position in leader selection; lower is better. Build Rank
// values with New, which checks the priority and tier; the fields are exported
// for reading.
type Rank struct {
	Priority int // see PriorityValue
	Tier     int // see Tier
	ID       uuid.UUID
}

// New returns the rank of node id with user priority p and capability tier
// tier. A NEVER node is a worker with no rank: ranked is false and r is the
// zero Rank. An unspecified or unknown priority, or a tier outside 1 to 4, is
// an error.
func New(p pb.Priority, tier int, id uuid.UUID) (r Rank, ranked bool, err error) {
	priority, ranked, err := PriorityValue(p)
	if err != nil {
		return Rank{}, false, fmt.Errorf("%w for node %s", err, id)
	}
	if tier < tierStrong || tier > tierBattery {
		return Rank{}, false, fmt.Errorf("rank: invalid capability tier %d for node %s, want %d to %d", tier, id, tierStrong, tierBattery)
	}
	if !ranked {
		return Rank{}, false, nil
	}
	return Rank{Priority: priority, Tier: tier, ID: id}, true, nil
}

// Less reports whether a outranks b: priority first, then tier, then the
// byte-wise order of the UUID.
func (a Rank) Less(b Rank) bool {
	if a.Priority != b.Priority {
		return a.Priority < b.Priority
	}
	if a.Tier != b.Tier {
		return a.Tier < b.Tier
	}
	return bytes.Compare(a.ID[:], b.ID[:]) < 0
}

// PriorityValue maps a user priority to its rank value. A NEVER node is a
// worker with no rank and returns (0, false, nil). An unspecified or unknown
// priority is an error.
func PriorityValue(p pb.Priority) (value int, ranked bool, err error) {
	if p == pb.Priority_PRIORITY_NEVER {
		return 0, false, nil
	}
	for _, pv := range priorityValues {
		if pv.priority == p {
			return pv.value, true, nil
		}
	}
	return 0, false, fmt.Errorf("rank: invalid priority %v", p)
}

// UserPriority returns the user priority whose rank value r carries: PREFER,
// NORMAL, or AVOID, the inverse of PriorityValue. A Rank that New did not
// make, such as the zero Rank of a worker, carries none, and UserPriority
// panics.
func (r Rank) UserPriority() pb.Priority {
	for _, pv := range priorityValues {
		if pv.value == r.Priority {
			return pv.priority
		}
	}
	panic(fmt.Sprintf("rank: the rank of node %s carries priority value %d, which no user priority has", r.ID, r.Priority))
}

// DefaultPriority is the priority a new node starts with: NEVER on battery,
// otherwise NORMAL.
func DefaultPriority(battery bool) pb.Priority {
	if battery {
		return pb.Priority_PRIORITY_NEVER
	}
	return pb.Priority_PRIORITY_NORMAL
}
