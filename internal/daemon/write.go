package daemon

import (
	"errors"
	"fmt"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// The errors with which a write fails on a node that does not lead (spec §7,
// "Writes").
var (
	// ErrNoLeader means no node is eligible to lead, so no node accepts
	// writes.
	ErrNoLeader = errors.New("daemon: no leader: no node is eligible to lead, so no write can be accepted")
	// ErrNotLeader means another node leads; the error names it.
	ErrNotLeader = errors.New("daemon: this node is not leader")
)

// levelOf is the data level that a kind of record needs, records.LevelOf. A
// test replaces it, to give a kind a level.
var levelOf = records.LevelOf

// Write stores value at k with a fresh stamp, if this node leads, and returns
// once the record is on this node's disk. The record must pass records.Check;
// one that does not is an error, and nothing is written. A node record is
// refused (errNodeRecord): UpdateNode writes those.
func (c *Core) Write(k store.Key, value []byte) error {
	_, err := c.requireMember("Write").writeRecord(store.Record{Key: k, Value: value}, nil)
	return err
}

// WriteIf writes value at k, as Write does, only if cond returns nil for the
// live record at k (ok false: none). cond runs under writeMu, so no write
// comes between its read and the write: it must neither write nor call
// anything that does. An error from cond is returned as it is, and nothing
// is written. It returns the stamp the record was written with, which is the
// record's version: no other write can have come between.
func (c *Core) WriteIf(k store.Key, value []byte, cond func(current store.Record, ok bool) error) (hlc.Stamp, error) {
	return c.requireMember("WriteIf").writeRecord(store.Record{Key: k, Value: value}, cond)
}

// DeleteIf stores a deletion marker at k, as Delete does, only if cond
// returns nil for the live record at k, under the rules of WriteIf.
func (c *Core) DeleteIf(k store.Key, cond func(current store.Record, ok bool) error) error {
	_, err := c.requireMember("DeleteIf").writeRecord(store.Record{Key: k, Deleted: true}, cond)
	return err
}

// Delete stores a deletion marker at k with a fresh stamp, under the rules of
// Write.
func (c *Core) Delete(k store.Key) error {
	_, err := c.requireMember("Delete").writeRecord(store.Record{Key: k, Deleted: true}, nil)
	return err
}

// WriteRecords writes the records that next returns, if this node leads, in
// one write: each its value, or a deletion marker if it is Deleted, with a
// fresh stamp. Either every record is stored or none is. next runs under
// writeMu, with the store the records go to, so no write comes between its
// reads and the write: it must neither write nor call anything that does.
// An error from next is returned as it is, and nothing is written; so is a
// record that records.Check refuses, or a node record (errNodeRecord), which
// refuses them all. It returns the stamp of each record, in order, once all
// are on this node's disk. Each record replicates as a single write's does.
func (c *Core) WriteRecords(next func(*store.Store) ([]store.Record, error)) ([]hlc.Stamp, error) {
	return c.requireMember("WriteRecords").writeAll(func(s *store.Store) ([]store.Record, error) {
		recs, err := next(s)
		if err != nil {
			return nil, err
		}
		for _, r := range recs {
			if r.Key.Kind == store.KindNode {
				return nil, fmt.Errorf("%w: refused the write of %s/%s", errNodeRecord, r.Key.Kind, r.Key.ID)
			}
		}
		return recs, nil
	})
}

// errNodeRecord means Write, WriteIf, Delete or WriteRecords was asked to
// write a node record.
var errNodeRecord = errors.New("daemon: a node record is written only by UpdateNode and amendNode, which change the record the store holds")

// writeRecord stores r, a record of any kind but a node record, as Write,
// WriteIf and Delete describe: if cond is not nil, only if it returns nil for
// the live record at r's key. It returns the stamp r was written with.
func (c *Core) writeRecord(r store.Record, cond func(current store.Record, ok bool) error) (hlc.Stamp, error) {
	if r.Key.Kind == store.KindNode {
		return hlc.Stamp{}, fmt.Errorf("%w: refused the write of %s/%s", errNodeRecord, r.Key.Kind, r.Key.ID)
	}
	return c.write(func(s *store.Store) (store.Record, bool, error) {
		if cond == nil {
			return r, true, nil
		}
		current, ok, err := s.Get(r.Key)
		if err != nil {
			return store.Record{}, false, fmt.Errorf("daemon: read %s/%s: %w", r.Key.Kind, r.Key.ID, err)
		}
		if err := cond(current, ok); err != nil {
			return store.Record{}, false, err
		}
		return r, true, nil
	})
}

// UpdateNode changes the record of node id, if this node leads. It and
// amendNode are the only ways this node writes a node record, so that no two
// of its changes of one record interleave, and none is lost: under writeMu,
// it reads the live record of id, and calls change with a copy of it, or with
// nil if the store holds none. change returns the record the store is to hold
// for id in its place, or nil for none:
//   - a record is written, sticky if it is REMOVED, as records.Check
//     requires; it must pass records.Check under id's key;
//   - nil deletes the record, which must be PENDING (errDeleteNotPending):
//     rejection and expiry are the only reasons to delete one (spec §11);
//   - what the store holds already, the record unchanged or nil for none,
//     writes nothing.
//
// A change that would leave the cluster with no leader-eligible node, its
// last one demoted or removed, is refused with ErrLastEligible (spec §12),
// and nothing is written. UpdateNode makes no hand-off: a leader ends its own
// eligibility with UpdateMember, RemoveNode or Leave, which hand off first.
//
// An error from change is returned as it is, and nothing is written. change
// runs under writeMu, and must neither write nor call anything that does.
func (c *Core) UpdateNode(id uuid.UUID, change func(current *pb.NodeRecord) (*pb.NodeRecord, error)) error {
	return c.requireMember("UpdateNode").updateNode(id, change)
}

// nodeUpdate is a change of a node record, as UpdateNode takes it.
type nodeUpdate func(current *pb.NodeRecord) (*pb.NodeRecord, error)

// updateNode is UpdateNode, on a member.
func (c *Core) updateNode(id uuid.UUID, change nodeUpdate) error {
	_, err := c.write(func(s *store.Store) (store.Record, bool, error) {
		return nodeChange(s, id, change)
	})
	return err
}

// amendNode is UpdateNode for what the leader keeps in a node record by
// itself and can write again at any time: the release a member reports. For a
// while two nodes may lead, as when a cluster starts, or its network is split,
// and of two versions of a record a merge keeps the later, whole. Stamped as
// UpdateNode's, this write would undo the rename or the priority that the
// other leader wrote, and this node hasn't heard of. So it is stamped right
// after the record it changes (store.Amend), and loses to another change of
// that record, but for the rare ones that hlc.Clock.After names. If this
// node's store has just taken one in, that is store.ErrSuperseded.
func (c *Core) amendNode(id uuid.UUID, change nodeUpdate) error {
	_, err := c.requireMember("amendNode").writeWith(func(h *holding) ([]store.Record, error) {
		// The stamp is read first: a record that a merge brings between the
		// two reads is later than base, and so supersedes r.
		base, _, err := h.store.Lookup(nodeKey(id))
		if err != nil {
			return nil, fmt.Errorf("daemon: read the record of node %s: %w", id, err)
		}
		r, ok, err := nodeChange(h.store, id, change)
		if err != nil || !ok {
			return nil, err
		}
		if err := records.Check(r); err != nil {
			return nil, err
		}
		stored, err := h.store.Amend(h.hlc, base.Stamp, r)
		if err != nil {
			return nil, fmt.Errorf("daemon: amend the record of node %s: %w", id, err)
		}
		return []store.Record{stored}, nil
	})
	return err
}

// nodeKey is the store key of node id's record.
func nodeKey(id uuid.UUID) store.Key { return store.Key{Kind: store.KindNode, ID: id.String()} }

// errDeleteNotPending means a change would delete a node record that is not
// PENDING.
var errDeleteNotPending = errors.New("daemon: only a PENDING node record may be deleted, as a join is rejected or expires")

// nodeChange returns the record that UpdateNode writes in s for change of
// node id's record, and false if it writes none, under the rules UpdateNode
// states. writeMu must be held.
func nodeChange(s *store.Store, id uuid.UUID, change nodeUpdate) (store.Record, bool, error) {
	current, held, err := records.Node(s, id)
	if err != nil {
		return store.Record{}, false, err
	}
	var given *pb.NodeRecord
	if held {
		given = proto.Clone(current).(*pb.NodeRecord)
	}
	next, err := change(given)
	if err != nil {
		return store.Record{}, false, err
	}
	switch {
	case next == nil && !held:
		return store.Record{}, false, nil
	case next == nil && current.GetState() != pb.NodeState_NODE_STATE_PENDING:
		return store.Record{}, false, fmt.Errorf("%w: node %s is %v", errDeleteNotPending, id, current.GetState())
	case held && next != nil && proto.Equal(next, current):
		return store.Record{}, false, nil
	}
	if records.IsReplicator(current) && !records.IsReplicator(next) {
		if err := checkNotLastEligible(s, id); err != nil {
			return store.Record{}, false, err
		}
	}
	k := nodeKey(id)
	if next == nil {
		return store.Record{Key: k, Deleted: true}, true, nil
	}
	value, err := proto.Marshal(next)
	if err != nil {
		return store.Record{}, false, fmt.Errorf("daemon: encode the record of node %s: %w", id, err)
	}
	return store.Record{Key: k, Value: value, Sticky: next.GetState() == pb.NodeState_NODE_STATE_REMOVED}, true, nil
}

// write is writeAll of the one record that next returns, or of none if next
// returns false. It returns the stamp of the record it wrote; none, the zero
// stamp, if it wrote nothing.
func (c *Core) write(next func(*store.Store) (store.Record, bool, error)) (hlc.Stamp, error) {
	stamps, err := c.writeAll(func(s *store.Store) ([]store.Record, error) {
		r, ok, err := next(s)
		if err != nil || !ok {
			return nil, err
		}
		return []store.Record{r}, nil
	})
	if len(stamps) == 0 {
		return hlc.Stamp{}, err
	}
	return stamps[0], err
}

// writeAll stores the records that next returns, if this node leads, all or
// none, and brings this node's in-memory state up to date with them before
// returning, so a caller that changed a node record sees the leader it now
// chooses. It does all of that under writeMu, which serializes this node's
// writes: no write comes between next's reads of the store it is given and the
// write of the records it returns, and the store is not released (release)
// before the in-memory state is up to date with the write. next returns no
// records to write nothing. A record whose kind needs a data level that the
// cluster is not at refuses them all, with a *records.LevelError. It returns
// the stamp of each record it wrote, in order, even when bringing the state up
// to date fails: the records are written then.
func (c *Core) writeAll(next func(*store.Store) ([]store.Record, error)) ([]hlc.Stamp, error) {
	return c.writeWith(func(h *holding) ([]store.Record, error) {
		recs, err := next(h.store)
		if err != nil || len(recs) == 0 {
			return nil, err
		}
		for _, r := range recs {
			if err := records.CheckLevel(h.store, levelOf(r.Key.Kind)); err != nil {
				return nil, err
			}
		}
		return put(h.store, h.hlc, recs...)
	})
}

// writeWith is writeAll of the records that write stores in the store this
// node holds, and returns as stored.
func (c *Core) writeWith(write func(*holding) ([]store.Record, error)) ([]hlc.Stamp, error) {
	if err := c.CheckLeading(); err != nil {
		return nil, err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	h, err := c.writable()
	if err != nil {
		return nil, err
	}
	stored, err := write(h)
	if err != nil || len(stored) == 0 {
		return nil, err
	}
	// Before applied, which may wake the replicator: it must see the write.
	c.wroteLeading.Store(true)
	stamps := make([]hlc.Stamp, len(stored))
	var errs []error
	for i, r := range stored {
		stamps[i] = r.Stamp
		errs = append(errs, c.applied(r))
	}
	return stamps, errors.Join(errs...)
}

// writable returns the store this node holds, to write to; writeMu must be
// held. A node that leads holds a store; one that became a worker since it
// last led, or was removed, holds none, and refuses the write with an error
// that is both ErrNotLeader, as every write that finds the node not leading
// is, and ErrNoStore, as every read of a store it does not hold is
// (heldOrNone): a node that compacts its store holds none meanwhile too. The
// store changes only under writeMu (release, replaceStore), so it stays the
// node's until writeMu is released.
func (c *Core) writable() (*holding, error) {
	h, err := c.heldOrNone()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotLeader, err)
	}
	return h, nil
}

// release makes this node hold no store, and returns what it held, or nil if
// it held none. It waits for the uses of the store under way through
// WithStore (roleMu), and for the write under way, if any (writeMu), so that
// nothing uses the store, and no write is made to it, once it is released.
func (c *Core) release() *holding { return c.releaseFor(false) }

// releaseToCompact releases the store as release does, to compact it
// (compaction): until the compaction clears compacting, a call that finds no
// store says the node is compacting it (heldOrNone).
func (c *Core) releaseToCompact() *holding { return c.releaseFor(true) }

// releaseFor releases the store, for release and releaseToCompact, and sets
// compacting as it does, so that the two change together.
func (c *Core) releaseFor(compacting bool) *holding {
	c.roleMu.Lock()
	defer c.roleMu.Unlock()
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.compacting.Store(compacting)
	return c.held.Swap(nil)
}

// CheckLeading returns nil if this node leads, and ErrNoLeader or
// ErrNotLeader otherwise.
func (c *Core) CheckLeading() error {
	leader, ok := c.Leader()
	switch {
	case !ok:
		return ErrNoLeader
	case leader != c.id.ID:
		return fmt.Errorf("%w: node %s leads", ErrNotLeader, leader)
	}
	return nil
}

// put checks recs with records.Check, each before anything is written, and
// stores them in s in one transaction, all or none (store.WriteBatch), with
// fresh stamps from stamps: each its value if it is live, a deletion marker
// if it is Deleted. It returns the records stored. Every write a node makes
// goes through it, Bootstrap's included, but amendNode's.
func put(s *store.Store, stamps *hlc.Clock, recs ...store.Record) ([]store.Record, error) {
	for _, r := range recs {
		if err := records.Check(r); err != nil {
			return nil, err
		}
	}
	stored, err := s.WriteBatch(stamps, recs)
	if err != nil {
		return nil, fmt.Errorf("daemon: write: %w", err)
	}
	return stored, nil
}

// applied brings what this node keeps in memory up to date with r, a record
// now in its store, from this node's own write or from a peer: the member view
// for a node record, the keyring and the store's sealer for a key wrap or the
// setting that names the current data key, the probation period for its
// setting, the cluster's data level for its, the reconciler's list, the
// folders marked for deletion, and the shares mounted and served for a
// workload, assignment, erase, share or cluster-folders record, and the
// reconciler's list for a secret record, whose value ID names the Podman
// secret in the files of the containers that name it. Records of any other
// kind change nothing here. It is safe to call more than once for the same
// record.
func (c *Core) applied(r store.Record) error {
	switch r.Key.Kind {
	case store.KindNode:
		return c.reloadMembers()
	case store.KindKeyWrap:
		return c.refreshKeyring()
	case store.KindWorkload, store.KindAssignment, store.KindErase, store.KindShare, store.KindClusterFolders, store.KindSecret:
		return c.reloadWorkloads()
	case store.KindSetting:
		switch r.Key.ID {
		case records.SettingProbationSeconds:
			return c.reloadProbation()
		case records.SettingCurrentDataKey:
			return c.refreshKeyring()
		case records.SettingGitPort, records.SettingServicesPort, records.SettingRegistryPort:
			return c.reloadSettings()
		case records.SettingDataLevel:
			return c.reloadLevel()
		}
	}
	return nil
}

// reload reloads everything applied keeps up to date.
func (c *Core) reload() error {
	if err := c.reloadMembers(); err != nil {
		return err
	}
	if err := c.refreshKeyring(); err != nil {
		return err
	}
	if err := c.reloadProbation(); err != nil {
		return err
	}
	if err := c.reloadSettings(); err != nil {
		return err
	}
	if err := c.reloadLevel(); err != nil {
		return err
	}
	return c.reloadWorkloads()
}

// refreshKeyring refreshes the keyring from the store, reports the wraps for
// this node that do not unwrap (reportUnusable), tells eligibility whether
// this node holds the current data key (spec §12), and has the store seal
// what it keeps under that key while this node holds it, and keep it plain
// while it does not (spec §7.6). It then wakes the sealing task (sealStore),
// which seals in place what the store kept plain meanwhile. Unusable wraps
// are not an error: only the addressee can tell a wrap is bad, so one bad
// wrap from a faulty leader would otherwise stop the node, and stop it again
// at every start.
func (c *Core) refreshKeyring() error {
	c.keyringMu.Lock()
	defer c.keyringMu.Unlock()
	h := c.heldStore("refreshKeyring")
	unusable, err := h.keyring.Refresh(h.store)
	if err != nil {
		return err
	}
	c.reportUnusable(unusable)
	dk, holds, err := h.keyring.HeldCurrent(h.store)
	if err != nil {
		return err
	}
	c.eligibility.SetHoldsKey(holds)
	if holds {
		h.store.SetSealer(secrets.NewValueSealer(h.keyring, dk))
	} else {
		h.store.SetSealer(nil)
	}
	wake(c.sealDue)
	return nil
}

// reportUnusable logs, at Error, each wrap for this node that does not
// unwrap: once, until its error changes, and again when it unwraps or is gone.
// The secrets under its data key cannot be opened meanwhile (secrets.ErrNoKey).
func (c *Core) reportUnusable(unusable []secrets.UnusableWrap) {
	failing := make(map[string]error, len(unusable))
	for _, u := range unusable {
		failing[u.KeyID] = u.Err
	}
	c.keyFailures.Settle(failing,
		"a key wrap for this node does not unwrap: the secrets under its data key cannot be opened",
		"the key wrap for this node no longer fails to unwrap")
}

// reloadMembers reloads the member view from the store, makes the Table
// forget every node that left the member list, reports this node's own
// record missing or back (OwnRecordMissing), saves its own priority to
// node.json if it changed (keepOwnPriority), and wakes the replicator: the
// Table does not announce a change of the view, so leader choice and the
// store peers must be asked again (membership.Table.OnChange).
//
// The Table never holds a forgotten node again while this process runs.
// Removal, the way a node leaves, is permanent; a node whose record is
// deleted or set back to PENDING is gone for this process too.
func (c *Core) reloadMembers() error {
	left, err := c.view.load(c.heldStore("reloadMembers").store)
	if err != nil {
		return err
	}
	for _, id := range left {
		c.table.Forget(id)
	}
	if c.view.holdsOwn() {
		c.ownRecord.Recovered(struct{}{}, "this node's own node record is back in its store: it is a member again")
	} else {
		c.ownRecord.Failed(struct{}{},
			"this node's own node record is missing from its store: it runs outside the cluster, and neither replicates nor leads",
			fmt.Errorf("the store holds no node record of node %s", c.id.ID))
	}
	c.keepOwnPriority()
	c.announceViewChange()
	return nil
}

// announceViewChange wakes what waits on a change of the member view, which
// the Table does not announce: the replicator and the role watch, or on a
// worker, followMembers.
func (c *Core) announceViewChange() {
	wake(c.viewChanged)
	wake(c.roleDue)
}

// wake sends on ch, whose buffer holds one wake-up, unless one is pending.
func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default: // a wake-up is already pending
	}
}

// reloadSettings reloads the cluster's settings from the store.
func (c *Core) reloadSettings() error {
	settings, err := records.Settings(c.heldStore("reloadSettings").store)
	if err != nil {
		return fmt.Errorf("daemon: load the settings: %w", err)
	}
	c.setPorts(settings)
	return nil
}

// reloadProbation reloads the cluster's probation period from the store.
func (c *Core) reloadProbation() error {
	c.probationMu.Lock()
	defer c.probationMu.Unlock()
	p, err := records.Probation(c.heldStore("reloadProbation").store)
	if err != nil {
		return fmt.Errorf("daemon: load the probation period: %w", err)
	}
	c.probation.Store(int64(p))
	return nil
}
