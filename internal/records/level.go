package records

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/store"
)

// The data level keeps machines on different releases in one cluster. A
// release refuses a batch of records that holds a kind it doesn't know, a
// setting it doesn't know, or a value its rules refuse, and with the batch
// everything else in it. So a build that adds one of those raises DataLevel,
// and nothing that needs the new level is written, sent or put in a digest
// until every approved member's build understands it (docs/compatibility.md).

// DataLevel is the highest data level this build understands. v0.1.0, which
// reports none, is at 0.
const DataLevel uint32 = 1

// OldestRelease is the oldest release this build shares a cluster with, and
// takes the data of. CI compares the API and the records with its tag (make
// breaking), and runs the two together (scripts/test-mixed-releases.sh).
const OldestRelease = "v0.1.0"

// SettingDataLevel is the cluster's data level, a whole number of at least
// 1, and unset at 0: read it with ClusterLevel. Only the leader writes it,
// by itself, and only to raise it. v0.1.0 refuses it, as it does everything
// of level 1.
const SettingDataLevel = "data-level"

// kindLevels is the data level each kind needs that v0.1.0 doesn't know.
var kindLevels = map[store.Kind]uint32{store.KindUpdate: 1}

// LevelOf returns the data level that the records of kind need: 0 for every
// kind of v0.1.0's.
func LevelOf(kind store.Kind) uint32 { return kindLevels[kind] }

// ClusterLevel returns the cluster's data level, as s holds it: 0 when it is
// unset.
func ClusterLevel(s *store.Store) (uint32, error) {
	value, ok, err := Setting(s, SettingDataLevel)
	if err != nil || !ok {
		return 0, err
	}
	level, err := parseLevel(value)
	if err != nil {
		return 0, fmt.Errorf("records: setting %q: %w", SettingDataLevel, err)
	}
	return level, nil
}

// parseLevel parses value, a data-level setting.
func parseLevel(value string) (uint32, error) {
	level, err := strconv.ParseUint(value, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("not a data level: %w", err)
	}
	if level == 0 {
		return 0, errors.New("data level 0; want at least 1")
	}
	return uint32(level), nil
}

// LowestLevel returns the lowest data level that the APPROVED nodes among
// nodes last reported, whether or not they are on now: the level the cluster
// may be raised to. It is 0 if none is APPROVED.
func LowestLevel(nodes []*pb.NodeRecord) uint32 {
	var lowest uint32
	found := false
	for _, n := range nodes {
		if n.GetState() != pb.NodeState_NODE_STATE_APPROVED {
			continue
		}
		if !found || n.GetDataLevel() < lowest {
			lowest, found = n.GetDataLevel(), true
		}
	}
	return lowest
}

// ErrOlderRelease tells a machine that its build is below the cluster's data
// level: it can't join, nor exchange records.
var ErrOlderRelease = errors.New("update this machine first")

// LevelError means that something needs a data level the cluster is not at.
type LevelError struct {
	Need uint32
	// Behind is the names of the approved members whose builds don't
	// understand Need, as they last reported. It is empty when each one
	// does, and the leader is about to raise the cluster's level.
	Behind []string
}

func (e *LevelError) Error() string {
	if len(e.Behind) == 0 {
		return "the update is finishing: try again in a minute"
	}
	return "update " + strings.Join(e.Behind, ", ") + " first"
}

// CheckLevel returns nil if the cluster, as s holds it, is at data level need
// or above, and a *LevelError otherwise.
func CheckLevel(s *store.Store, need uint32) error {
	if need == 0 {
		return nil
	}
	level, err := ClusterLevel(s)
	if err != nil {
		return err
	}
	if level >= need {
		return nil
	}
	nodes, err := Nodes(s)
	if err != nil {
		return err
	}
	refusal := &LevelError{Need: need}
	for _, n := range nodes {
		if n.GetState() == pb.NodeState_NODE_STATE_APPROVED && n.GetDataLevel() < need {
			refusal.Behind = append(refusal.Behind, n.GetName())
		}
	}
	return refusal
}
