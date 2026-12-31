package daemon

import (
	"errors"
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
// the record holds others. The write gives way to a change of the record that
// another leader made (amendNode). A member that is not connected keeps those it
// last reported.
func (c *Core) recordReleases(s *store.Store) error {
	reported := c.reportedReleases()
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
		err = c.amendNode(id, func(current *pb.NodeRecord) (*pb.NodeRecord, error) {
			if current.GetState() == pb.NodeState_NODE_STATE_APPROVED { // it may have been removed since
				current.Version, current.DataLevel = version, r.DataLevel
			}
			return current, nil
		})
		if errors.Is(err, store.ErrSuperseded) {
			continue // a merge brought another change of the record, which calls for a round of its own
		}
		if err != nil {
			return fmt.Errorf("daemon: record the release of node %s: %w", id, err)
		}
		c.cfg.Log.Info("a member reports another release", "node", id, "name", n.GetName(), "version", version, "level", r.DataLevel)
	}
	return nil
}

// reportedReleases returns the release that each connected node reports, and
// this node's own.
func (c *Core) reportedReleases() map[uuid.UUID]membership.Release {
	reported := c.table.Releases()
	reported[c.id.ID] = membership.Release{Version: c.cfg.Version, DataLevel: c.cfg.DataLevel}
	return reported
}

// raiseLevel raises the cluster's data level to the lowest that its APPROVED
// members last reported, if that is above it. It never lowers it. Of a member
// that is connected, the level it reports now counts beside its record's
// (records.LowestLevel): a merge may have brought an older version of the
// record since recordReleases.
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
		reported := c.reportedReleases()
		for _, n := range nodes {
			id, err := uuid.Parse(n.GetId())
			if err != nil {
				return nil, fmt.Errorf("the node record of %q: %w", n.GetId(), err)
			}
			if r, known := reported[id]; known {
				n.DataLevel = min(n.GetDataLevel(), r.DataLevel)
			}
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
	last, err := api.UpdateForDoctor(apiNode{Core: c, holds: true}, s)
	if err != nil {
		return err
	}
	on := map[string]bool{c.id.ID.String(): true}
	for _, p := range c.table.Connected() {
		on[p.From.String()] = true
	}
	c.releases.Store(releasesCheckOf(nodes, on, level, c.cfg.DataLevel, last))
	return nil
}

// releasesCheckOf returns the Doctor's Releases check of nodes, a cluster's
// node records, of which those in on, by ID, are connected, at data level
// level, on a leader whose build understands build; or nil if there is nothing
// to say. last is the last update. It is one line, of the first of these that
// holds:
//   - an APPROVED member's build is below the cluster's level: it takes part in
//     nothing until it is updated;
//   - the last update failed, before every member was on its release;
//   - a member's build is below this one's level: it holds back what this
//     release adds, even while it is off, until it is updated or removed. While
//     an update runs, that is a note;
//   - the last update was stopped by hand before every member was on its
//     release: a note, as a person chose it.
//
// The check is contained: this node runs its containers all the same.
func releasesCheckOf(nodes []*pb.NodeRecord, on map[string]bool, level, build uint32, last api.DoctorsUpdate) *doctor.Check {
	var behind, holding []*pb.NodeRecord
	for _, n := range nodes {
		switch {
		case n.GetState() != pb.NodeState_NODE_STATE_APPROVED:
		case n.GetDataLevel() < level:
			behind = append(behind, n)
		case n.GetDataLevel() < build:
			holding = append(holding, n)
		}
	}
	row := func(found, fix string, note bool) *doctor.Check {
		return &doctor.Check{Name: "Releases", Found: found, Fix: fix, Note: note, Contained: true}
	}
	switch {
	case len(behind) > 0:
		found, fix := olderReleases(behind, on)
		return row(found, fix, false)
	case last.Stopped != "" && !last.ByHand:
		return row("update to "+last.Stopped, "update again", false)
	case len(holding) > 0:
		found, fix := olderReleases(holding, on)
		return row(found, fix, last.Running)
	case last.Stopped != "":
		return row("update to "+last.Stopped, "update again", true)
	}
	return nil
}

// olderReleases is what the Doctor finds of nodes, which are on an older
// release, and what to do: update those in on, by ID, and turn on or remove
// the others.
func olderReleases(nodes []*pb.NodeRecord, on map[string]bool) (found, fix string) {
	var all, update, off, fixes []string
	for _, n := range nodes {
		all = append(all, n.GetName())
		if on[n.GetId()] {
			update = append(update, n.GetName())
		} else {
			off = append(off, n.GetName())
		}
	}
	if len(update) > 0 {
		fixes = append(fixes, "update "+strings.Join(update, ", "))
	}
	if len(off) > 0 {
		fixes = append(fixes, "turn on or remove "+strings.Join(off, ", "))
	}
	return "older release on " + strings.Join(all, ", "), strings.Join(fixes, "; ")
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
