package daemon

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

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

// Write stores value at k with a fresh stamp, if this node leads, and returns
// once the record is on this node's disk. The record must pass records.Check;
// one that does not is an error, and nothing is written.
func (c *Core) Write(k store.Key, value []byte, sticky bool) error {
	return c.requireMember("Write").write(store.Record{Key: k, Value: value, Sticky: sticky})
}

// Delete stores a deletion marker at k with a fresh stamp, under the rules of
// Write. A node record may be deleted only while it is PENDING: rejection
// and expiry are the only reasons to delete one (spec §11). Deleting any
// other is refused, and nothing is written.
func (c *Core) Delete(k store.Key) error {
	return c.requireMember("Delete").write(store.Record{Key: k, Deleted: true})
}

// write stores r, as Write and Delete describe, and brings this node's
// in-memory state up to date with it before returning, so a caller that
// changed a node record sees the leader it now chooses.
func (c *Core) write(r store.Record) error {
	if err := c.checkLeading(); err != nil {
		return err
	}
	stored, err := c.checkedPut(r)
	if err != nil {
		return err
	}
	// Before applied, which may wake the replicator: it must see the write.
	c.wroteLeading.Store(true)
	return c.applied(stored)
}

// checkedPut makes the checks of the store that r must pass, and stores r
// with put, under writeMu: a deletion of a node record must find the record
// PENDING (checkDeletable). Every write of this node goes through it, so no
// write comes between that check and the deletion, and every writer of node
// records, now or later, keeps the rule without a lock of its own.
func (c *Core) checkedPut(r store.Record) (store.Record, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if r.Deleted && r.Key.Kind == store.KindNode {
		if err := c.checkDeletable(r.Key); err != nil {
			return store.Record{}, err
		}
	}
	return put(c.store, c.hlc, r)
}

// errDeleteNotPending means a write would delete a node record that is not
// PENDING.
var errDeleteNotPending = errors.New("daemon: only a PENDING node record may be deleted, as a join is rejected or expires")

// checkDeletable returns nil if the store holds a live PENDING record at k, a
// node record's key, and errDeleteNotPending, saying what it holds,
// otherwise. A key that is not a UUID in canonical form holds none.
func (c *Core) checkDeletable(k store.Key) error {
	id, err := uuid.Parse(k.ID)
	if err != nil || id.String() != k.ID {
		return fmt.Errorf("%w: %q is not a node's UUID in canonical form, under which no node record is held", errDeleteNotPending, k.ID)
	}
	n, ok, err := records.Node(c.store, id)
	switch {
	case err != nil:
		return err
	case !ok:
		return fmt.Errorf("%w: the store holds no live record of node %s", errDeleteNotPending, id)
	case n.GetState() != pb.NodeState_NODE_STATE_PENDING:
		return fmt.Errorf("%w: node %s is %v", errDeleteNotPending, id, n.GetState())
	}
	return nil
}

// checkLeading returns nil if this node leads, and ErrNoLeader or
// ErrNotLeader otherwise.
func (c *Core) checkLeading() error {
	leader, ok := c.Leader()
	switch {
	case !ok:
		return ErrNoLeader
	case leader != c.id.ID:
		return fmt.Errorf("%w: node %s leads", ErrNotLeader, leader)
	}
	return nil
}

// put checks r with records.Check, before anything is written, and stores it
// in s with a fresh stamp from stamps: the value if r is live, a deletion
// marker if r.Deleted. It returns the record stored. Every write a node makes
// goes through it, Bootstrap's included.
func put(s *store.Store, stamps *hlc.Clock, r store.Record) (store.Record, error) {
	if err := records.Check(r); err != nil {
		return store.Record{}, err
	}
	var stored store.Record
	var err error
	if r.Deleted {
		stored, err = s.Delete(stamps, r.Key)
	} else {
		stored, err = s.Put(stamps, r.Key, r.Value, r.Sticky)
	}
	if err != nil {
		return store.Record{}, fmt.Errorf("daemon: write %s/%s: %w", r.Key.Kind, r.Key.ID, err)
	}
	return stored, nil
}

// applied brings what this node keeps in memory up to date with r, a record
// now in its store, from this node's own write or from a peer: the member
// view for a node record, the keyring for a key wrap, and the probation
// period for its setting. Records of any other kind change nothing here. It
// is safe to call more than once for the same record.
func (c *Core) applied(r store.Record) error {
	switch r.Key.Kind {
	case store.KindNode:
		return c.reloadMembers()
	case store.KindKeyWrap:
		return c.refreshKeyring()
	case store.KindSetting:
		if r.Key.ID == records.SettingProbationSeconds {
			return c.reloadProbation()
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
	return c.reloadProbation()
}

// refreshKeyring refreshes the keyring from the store, and reports the wraps
// for this node that do not unwrap (reportUnusable). They are not an error:
// only the addressee can tell a wrap is bad, so one bad wrap from a faulty
// leader would otherwise stop the node, and stop it again at every start.
func (c *Core) refreshKeyring() error {
	c.keyringMu.Lock()
	defer c.keyringMu.Unlock()
	unusable, err := c.keyring.Refresh(c.store)
	if err != nil {
		return err
	}
	c.reportUnusable(unusable)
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
	c.keyFailures.settle(failing,
		"a key wrap for this node does not unwrap: the secrets under its data key cannot be opened",
		"the key wrap for this node no longer fails to unwrap")
}

// reloadMembers reloads the member view from the store, makes the Table
// forget every node that left the member list, reports this node's own
// record missing or back (OwnRecordMissing), and wakes the replicator: the
// Table does not announce a change of the view, so leader choice and the
// store peers must be asked again (membership.Table.OnChange).
//
// The Table never holds a forgotten node again while this process runs.
// Removal, the way a node leaves, is permanent; a node whose record is
// deleted or set back to PENDING is gone for this process too.
func (c *Core) reloadMembers() error {
	left, err := c.view.load(c.store)
	if err != nil {
		return err
	}
	for _, id := range left {
		c.table.Forget(id)
	}
	if c.view.holdsOwn() {
		c.ownRecord.recovered(struct{}{}, "this node's own node record is back in its store: it is a member again")
	} else {
		c.ownRecord.failed(struct{}{},
			"this node's own node record is missing from its store: it runs outside the cluster, and neither replicates nor leads",
			fmt.Errorf("the store holds no node record of node %s", c.id.ID))
	}
	c.announceViewChange()
	return nil
}

// announceViewChange wakes what waits on a change of the member view, which
// the Table does not announce: the replicator, or on a worker,
// followMembers.
func (c *Core) announceViewChange() {
	select {
	case c.viewChanged <- struct{}{}:
	default: // a wake-up is already pending
	}
}

// reloadProbation reloads the cluster's probation period from the store.
func (c *Core) reloadProbation() error {
	c.probationMu.Lock()
	defer c.probationMu.Unlock()
	p, err := probationOf(c.store)
	if err != nil {
		return err
	}
	c.probation.Store(int64(p))
	return nil
}

// probationOf returns the probation period that s records.
func probationOf(s *store.Store) (time.Duration, error) {
	p, err := records.Probation(s)
	if err != nil {
		return 0, fmt.Errorf("daemon: load the probation period: %w", err)
	}
	return p, nil
}
