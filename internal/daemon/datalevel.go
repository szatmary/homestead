package daemon

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/api"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// The cluster's data level (records.ClusterLevel) as this node keeps it. Each
// node reports the level its build understands in its heartbeats. The leader
// writes a member's to its node record when it changes, with the release it runs,
// which an update asks of one that is off (api.Updates), and raises the
// cluster's to the lowest among the approved members, those switched off
// included, as they last reported (keepLevel). Once the level is raised, a
// member that reports a lower one, as a machine set back to an older release
// does, is behind: no node follows it, or exchanges records with it
// (membership.Table.Behind), until it is updated.

// setLevel takes in level, the cluster's data level: the table's peers below
// it are behind, and node.json holds it. A level above this build's is an
// error, naming both: this build doesn't understand the cluster's records.
func (c *Core) setLevel(level uint32) error {
	if level > c.cfg.DataLevel {
		return fmt.Errorf("daemon: the cluster's data is at level %d, and this release of Homestead reads up to level %d: %w", level, c.cfg.DataLevel, records.ErrOlderRelease)
	}
	c.hearLevel(level)
	return nil
}

// hearLevel takes in level, the cluster's data level as an approved member's
// heartbeat reports it, which this node may not know: it was off as the level
// rose, or is a worker whose member list comes later. Of a level above this
// build's it takes in this build's alone, which the cluster is past as well:
// the members then refuse this node, saying so (records.ErrOlderRelease), and
// this node follows none that is further behind.
func (c *Core) hearLevel(level uint32) {
	level = min(level, c.cfg.DataLevel)
	c.table.SetClusterLevel(level)
	c.local.keepLevel(level)
}

// reloadLevel reloads the cluster's data level from the store.
func (c *Core) reloadLevel() error {
	level, err := records.ClusterLevel(c.heldStore("reloadLevel").store)
	if err != nil {
		return fmt.Errorf("daemon: load the cluster's data level: %w", err)
	}
	return c.setLevel(level)
}

// keepLevel is the leader's housekeeping of the cluster's data level, over s,
// the store this node holds: it records the release that each connected member
// reports, and its own, in their node records (recordReleases); raises the
// cluster's level (raiseLevel); and makes the Doctor's check of the members
// that hold it back (checkReleases).
func (c *Core) keepLevel(s *store.Store) error {
	if err := c.recordReleases(s); err != nil {
		return err
	}
	if err := c.raiseLevel(); err != nil {
		return err
	}
	return c.checkReleases(s)
}

// recordReleases writes, to the node record of each APPROVED member that is
// connected, and of this node, the version and the data level it reports, if
// the record holds others. A member that is not connected keeps those it last
// reported.
func (c *Core) recordReleases(s *store.Store) error {
	reported := c.table.Releases()
	reported[c.id.ID] = membership.Release{Version: c.cfg.Version, DataLevel: c.cfg.DataLevel}
	nodes, err := records.Nodes(s)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		id, err := uuid.Parse(n.GetId())
		if err != nil {
			return fmt.Errorf("daemon: the node record of %q: %w", n.GetId(), err)
		}
		r, known := reported[id]
		version := records.Line(r.Version)
		if !known || n.GetState() != pb.NodeState_NODE_STATE_APPROVED || n.GetDataLevel() == r.DataLevel && n.GetVersion() == version {
			continue
		}
		err = c.UpdateNode(id, func(current *pb.NodeRecord) (*pb.NodeRecord, error) {
			if current.GetState() == pb.NodeState_NODE_STATE_APPROVED { // it may have been removed since
				current.Version, current.DataLevel = version, r.DataLevel
			}
			return current, nil
		})
		if err != nil {
			return fmt.Errorf("daemon: record the release of node %s: %w", id, err)
		}
		c.cfg.Log.Info("a member reports another release", "node", id, "name", n.GetName(), "version", version, "level", r.DataLevel)
	}
	return nil
}

// raiseLevel raises the cluster's data level to the lowest that its APPROVED
// members last reported (records.LowestLevel), if that is above it. It never
// lowers it.
func (c *Core) raiseLevel() error {
	var lowest uint32
	stamps, err := c.WriteRecords(func(s *store.Store) ([]store.Record, error) {
		level, err := records.ClusterLevel(s)
		if err != nil {
			return nil, err
		}
		nodes, err := records.Nodes(s)
		if err != nil {
			return nil, err
		}
		if lowest = records.LowestLevel(nodes); lowest <= level {
			return nil, nil
		}
		value, err := proto.Marshal(&pb.SettingRecord{Name: records.SettingDataLevel, Value: strconv.FormatUint(uint64(lowest), 10)})
		if err != nil {
			return nil, fmt.Errorf("encode setting %q: %w", records.SettingDataLevel, err)
		}
		return []store.Record{{Key: store.Key{Kind: store.KindSetting, ID: records.SettingDataLevel}, Value: value}}, nil
	})
	if err != nil {
		return fmt.Errorf("daemon: raise the cluster's data level: %w", err)
	}
	if len(stamps) > 0 {
		c.cfg.Log.Info("raised the cluster's data level: every member's release understands it", "level", lowest)
	}
	return nil
}

// checkReleases makes the Doctor's Releases check from s, and the heartbeats.
func (c *Core) checkReleases(s *store.Store) error {
	level, err := records.ClusterLevel(s)
	if err != nil {
		return err
	}
	nodes, err := records.Nodes(s)
	if err != nil {
		return err
	}
	updating, stopped, err := api.DoctorsUpdate(apiNode{Core: c, holds: true}, s)
	if err != nil {
		return err
	}
	c.releases.Store(releasesCheckOf(nodes, level, c.cfg.DataLevel, updating, stopped))
	return nil
}

// releasesCheckOf returns the Doctor's Releases check of nodes, a cluster's
// node records, at data level level, on a leader whose build understands
// build, or nil if there is nothing to change. It is one line, of the first of
// these that holds:
//   - an APPROVED member's build is below the cluster's level: it takes part in
//     nothing until it is updated;
//   - the last update stopped before every member was on its release: stopped is
//     then what there is to say of it (api.DoctorsUpdate);
//   - a member's build is below this one's level: it holds back what this
//     release adds, even while it is off, until it is updated or removed. While
//     an update runs, as updating says, that is a note.
//
// The check is contained: this node runs its containers all the same.
func releasesCheckOf(nodes []*pb.NodeRecord, level, build uint32, updating bool, stopped string) *doctor.Check {
	var behind, holding []string
	for _, n := range nodes {
		switch {
		case n.GetState() != pb.NodeState_NODE_STATE_APPROVED:
		case n.GetDataLevel() < level:
			behind = append(behind, n.GetName())
		case n.GetDataLevel() < build:
			holding = append(holding, n.GetName())
		}
	}
	check := &doctor.Check{Name: "Releases", Contained: true}
	older := func(names []string) *doctor.Check {
		listed := strings.Join(names, ", ")
		check.Found, check.Fix = "older release on "+listed, "update "+listed
		return check
	}
	switch {
	case len(behind) > 0:
		return older(behind)
	case stopped != "":
		check.Found, check.Fix = "update to "+stopped, "update again"
		return check
	case len(holding) > 0:
		check.Note = updating
		return older(holding)
	}
	return nil
}

// releasesCheck returns the Releases check this node made as it led, and
// whether it is shown: while this node leads, as leader says, and there is
// something to change.
func (c *Core) releasesCheck(leader uuid.UUID) (doctor.Check, bool) {
	check := c.releases.Load()
	if check == nil || leader != c.id.ID {
		return doctor.Check{}, false
	}
	return *check, true
}
