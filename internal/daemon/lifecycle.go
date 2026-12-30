package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/rank"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// Changing a node's role, and its membership (spec §12, "Role changes",
// "Leaving and removal"). The leader writes the change of the node's record
// (UpdateNode); the node itself then acts on its own record (role.go). Two
// rules guard a change that ends a node's eligibility:
//   - the last leader-eligible node cannot be demoted or removed
//     (ErrLastEligible): the cluster would have no store, and no data key.
//     Every change of a node record is under this rule (nodeChange);
//   - a leader that demotes or removes itself hands off first (handOff): a
//     peer that will lead next must hold the data key, and all the leader
//     wrote, and the change.

var (
	// ErrLastEligible means a change would demote or remove the cluster's
	// last leader-eligible node: the last APPROVED node whose priority is not
	// NEVER, as the store records it (records.Replicators). Every refusal
	// wraps it last, with the daemon's prefix, so that it ends with the
	// sentence the page shows (spec §7.3): its text has no prefix of its own.
	ErrLastEligible = errors.New("the last leader-eligible node cannot be demoted or removed. At least one node must store the CA: turn it on for another node first.")
	// ErrHandoffTimeout means a leader that demotes or removes itself brought
	// no leader-eligible peer up to date within HandoffTimeout: the change
	// isn't written, though a removal's planned moves may have been
	// (moveClusterFoldersOff), and the node still leads.
	ErrHandoffTimeout = errors.New("daemon: no leader-eligible peer was brought up to date within the hand-off's time, so the change isn't made")
	// ErrHandoffUnconfirmed means a leader that demotes or removes itself
	// wrote the change, but the peer it handed off to did not confirm that it
	// holds it within HandoffTimeout. The node keeps its files, and deletes
	// them once a leader-eligible peer confirms the change (watchRole). Leave
	// returns it again while the removal stays unconfirmed.
	ErrHandoffUnconfirmed = errors.New("daemon: the change is written, but no leader-eligible peer has confirmed it yet: this node keeps its files until one does")
	// ErrNotLastEligible means Leave was asked to destroy the cluster on a
	// node that is not the last leader-eligible node, which alone may.
	ErrNotLastEligible = errors.New("daemon: leave: destroyCluster is only for the last leader-eligible node, and this node is not")
	// ErrNoLeaderAnswered means a node asked the leader for what only the
	// leader does, and no leader did it: none could be reached, or the one
	// reached refused.
	ErrNoLeaderAnswered = errors.New("daemon: no leader answered this node's call")
	// ErrNodeRemoved is how Run ends for a node that is no longer a member of
	// its cluster: a peer refused it as removed, its own record became
	// REMOVED, or it left (Leave). Its cluster files are deleted, and it is
	// uninitialized: the daemon starts it again as such, with a new Core.
	ErrNodeRemoved = errors.New("daemon: this node is no longer a member of its cluster: its cluster files are deleted, and it is uninitialized")
)

// HandoffTimeout bounds the hand-off of a leader that demotes or removes
// itself, all of its steps together (handOff).
const HandoffTimeout = 30 * time.Second

// errNotApproved means UpdateMember or RemoveNode named a node that is not an
// APPROVED member: the store holds no record of it, or one that is PENDING
// or REMOVED. The error says which.
var errNotApproved = errors.New("daemon: not an APPROVED member")

// errInvalidChange means UpdateMember was given a change that breaks a rule
// (MemberChange.check). The error says which.
var errInvalidChange = errors.New("daemon: invalid member change")

// MemberChange is a change of an APPROVED member's record that UpdateMember
// makes: each field that is set replaces the record's.
type MemberChange struct {
	// Name is the member's new display name, which follows records.CheckName.
	Name *string
	// Priority is the member's new priority, a valid one (rank.PriorityValue).
	Priority *pb.Priority
	// Builds is whether the member builds images.
	Builds *bool
}

// check returns an error saying what is wrong with m, if anything: it changes
// nothing, or a field it sets breaks its rule.
func (m MemberChange) check() error {
	if m.Name == nil && m.Priority == nil && m.Builds == nil {
		return errors.New("it sets neither a name, a priority nor builds")
	}
	if m.Name != nil {
		if err := records.CheckName(*m.Name); err != nil {
			return err
		}
	}
	if m.Priority != nil {
		if _, _, err := rank.PriorityValue(*m.Priority); err != nil {
			return err
		}
	}
	return nil
}

// UpdateMember makes change of the record of node id, an APPROVED member, in
// one write, if this node leads. A change that breaks a rule (check) is
// errInvalidChange, and a node that is not an APPROVED member,
// errNotApproved.
//
// Setting NEVER on a leader-eligible node makes it a worker, under both
// rules of spec §12: it is refused with ErrLastEligible, and nothing is
// written, if the node is the last leader-eligible one; and on the node that
// leads, it is made only after a hand-off (handOff), which may fail with
// ErrHandoffTimeout or ErrHandoffUnconfirmed. The node deletes its store once
// a leader-eligible peer confirms the change, and the leader's housekeeping
// deletes its wrap. Setting a rank on a worker promotes it (takeMembers),
// unless its latest Doctor check of Podman did not pass: a leader-eligible
// node runs the services container, with Podman, so that is refused with
// join.ErrNeedsPodman (checkPodman).
func (c *Core) UpdateMember(id uuid.UUID, change MemberChange) error {
	c.requireMember("UpdateMember")
	if err := change.check(); err != nil {
		return fmt.Errorf("%w: update node %s: %w", errInvalidChange, id, err)
	}
	update := func(current *pb.NodeRecord) (*pb.NodeRecord, error) {
		if current == nil {
			return nil, fmt.Errorf("%w: update node %s: the store holds no record of it", errNotApproved, id)
		}
		if current.GetState() != pb.NodeState_NODE_STATE_APPROVED {
			return nil, fmt.Errorf("%w: update node %s: it is %v; only an APPROVED member's record may change", errNotApproved, id, current.GetState())
		}
		if change.Name != nil {
			current.Name = *change.Name
		}
		if change.Priority != nil {
			promotes := current.GetPriority() == pb.Priority_PRIORITY_NEVER && *change.Priority != pb.Priority_PRIORITY_NEVER
			if promotes {
				if err := c.checkPodman(id); err != nil {
					return nil, fmt.Errorf("daemon: update node %s: %w", id, err)
				}
			}
			current.Priority = *change.Priority
		}
		if change.Builds != nil {
			current.Builds = change.Builds
		}
		return current, nil
	}
	if change.Priority != nil && *change.Priority == pb.Priority_PRIORITY_NEVER {
		return c.endEligibility(context.Background(), id, update)
	}
	return c.updateNode(id, update)
}

// RemoveNode records node id, an APPROVED member, as REMOVED, if this node
// leads (spec §12, "Leaving and removal"). Its record is trimmed
// (records.RemovedNode), and sticky, as records.Check requires of every
// REMOVED record and of no other: it wins against every version that is not
// REMOVED, whatever its stamp (store.Wins), so only a later REMOVED version
// replaces it, as trimOldRemoved's does. Every peer then refuses the node as
// removed, the node deletes its cluster files as it finds out (removed), and
// the leader's housekeeping deletes its wrap.
//
// It is under both rules of spec §12, as UpdateMember's NEVER is. A node that
// is not an APPROVED member is refused with errNotApproved, as UpdateMember
// refuses it: one REMOVED already, whose error also satisfies
// errors.Is(err, join.ErrRemovedAlready), as join.Server.Leave needs; one
// the store holds no record of; and a PENDING one, which is not a member:
// its join is rejected instead (join.Server.Reject).
//
// Unless force is set, the charge of each container with Cluster folders whose
// copy in charge is a connected node's first moves to another copy, as a
// planned move (moveClusterFoldersOff), which may fail the removal with
// join.ErrNotMoved; with force, the node is removed at once, and the charge
// moves after as from a node gone.
func (c *Core) RemoveNode(id uuid.UUID, force bool) error {
	c.requireMember("RemoveNode")
	return c.removeNode(context.Background(), id, force)
}

// removeNode is RemoveNode, whose planned moves, and hand-off, if this node
// removes itself, end when ctx does. A removal that would be refused is
// refused before anything moves.
func (c *Core) removeNode(ctx context.Context, id uuid.UUID, force bool) error {
	// Once, so that a hand-off, which looks at the change before it writes
	// it (changeDue), writes the record it looked at.
	at := c.cfg.Clock.Now()
	removal := func(current *pb.NodeRecord) (*pb.NodeRecord, error) {
		if current == nil {
			return nil, fmt.Errorf("%w: remove node %s: the store holds no record of it", errNotApproved, id)
		}
		switch current.GetState() {
		case pb.NodeState_NODE_STATE_APPROVED:
			return records.RemovedNode(current, at), nil
		case pb.NodeState_NODE_STATE_REMOVED:
			return nil, fmt.Errorf("%w: remove node %s: %w", errNotApproved, id, join.ErrRemovedAlready)
		case pb.NodeState_NODE_STATE_PENDING:
			return nil, fmt.Errorf("%w: remove node %s: it is PENDING, not a member: reject its join instead", errNotApproved, id)
		}
		return nil, fmt.Errorf("daemon: remove node %s: its record is %v", id, current.GetState())
	}
	if !force {
		if _, _, err := c.changeDue(id, removal); err != nil {
			return err
		}
		if err := c.moveClusterFoldersOff(ctx, id); err != nil {
			return err
		}
	}
	return c.endEligibility(ctx, id, removal)
}

// MoveClusterFoldersOff moves the charge of each container with Cluster folders
// whose copy in charge is node id's to another copy, as planned moves, and
// returns once each new copy in charge has started in charge, or a
// *join.NotMovedError (moveClusterFoldersOff): as a removal does first, for a
// node that leaves, and asks it before it departs (Leave). It is join.Server's.
func (c *Core) MoveClusterFoldersOff(ctx context.Context, id uuid.UUID) error {
	c.requireMember("MoveClusterFoldersOff")
	return c.moveClusterFoldersOff(ctx, id)
}

// trimOldRemoved trims each REMOVED record of s written before removal
// trimmed records, which carries no removed_at (records.Check), as
// RemoveNode now does (records.RemovedNode), with removed_at the wall time of
// the record's stamp, when its removal was written. The leader's housekeeping
// runs it; a record trimmed already is left as it is, so a run that finds
// none writes nothing. It tries every one, and returns the errors of the
// writes that failed. A node record that records.Check refuses, which no
// write stores, ends it at once, with that error, before the records after
// it are tried.
func (c *Core) trimOldRemoved(s *store.Store) error {
	recs, err := s.List(store.KindNode)
	if err != nil {
		return fmt.Errorf("daemon: trim the records of removed nodes: %w", err)
	}
	var errs []error
	for _, r := range recs {
		n, err := records.CheckedNode(r)
		if err != nil {
			return fmt.Errorf("daemon: trim the records of removed nodes: %w", err)
		}
		if !untrimmed(n) {
			continue
		}
		at := time.UnixMilli(r.Stamp.Wall)
		// records.CheckedNode checked that the id is a UUID in canonical form.
		err = c.UpdateNode(uuid.MustParse(n.GetId()), func(current *pb.NodeRecord) (*pb.NodeRecord, error) {
			if !untrimmed(current) {
				return current, nil // trimmed since the look: left as it is
			}
			return records.RemovedNode(current, at), nil
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("daemon: trim the record of removed node %s: %w", n.GetId(), err))
		}
	}
	return errors.Join(errs...)
}

// untrimmed reports whether rec, a node record that records.Check accepts,
// or nil for none, is REMOVED and was written before removal trimmed
// records: it carries no removed_at.
func untrimmed(rec *pb.NodeRecord) bool {
	return rec.GetState() == pb.NodeState_NODE_STATE_REMOVED && rec.GetRemovedAt() == nil
}

// endEligibility writes change, which leaves node id NEVER or REMOVED, so
// with no eligibility, under both rules of spec §12: like every change of a
// node record, it is refused with ErrLastEligible if id is the last
// leader-eligible node (nodeChange); and if id is this node, it is written
// by a hand-off (handOff), which ends when ctx does.
func (c *Core) endEligibility(ctx context.Context, id uuid.UUID, change nodeUpdate) error {
	if id == c.id.ID {
		return c.handOff(ctx, change)
	}
	return c.updateNode(id, change)
}

// checkNotLastEligible returns ErrLastEligible if node id is the only node
// that s records as leader-eligible (records.Replicators), and nil
// otherwise.
func checkNotLastEligible(s *store.Store, id uuid.UUID) error {
	replicators, err := records.Replicators(s)
	if err != nil {
		return err
	}
	if len(replicators) == 1 && replicators[0].GetId() == id.String() {
		return fmt.Errorf("daemon: node %s is the only APPROVED node whose priority is not NEVER: %w", id, ErrLastEligible)
	}
	return nil
}

// handOff writes change of this node's own record, which may end its
// eligibility, if this node leads (spec §12, "Role changes"). In order, all
// within HandoffTimeout and ctx:
//  1. it checks that change would be written, under the rules UpdateNode and
//     change apply, and writes nothing, and calls no peer, if not;
//  2. it brings a store peer that holds the data key up to date
//     (bringUpToDate): failing that, it returns ErrHandoffTimeout, and
//     nothing is written;
//  3. it writes change (UpdateNode);
//  4. it has that peer confirm that it holds the change (confirmWith):
//     failing that, it returns ErrHandoffUnconfirmed.
//
// Then, as the change says, the role watch, which no look makes meanwhile,
// confirms the change again, and deletes the node's files (watchRole): no
// file is deleted that no peer has confirmed the node no longer needs.
func (c *Core) handOff(ctx context.Context, change nodeUpdate) error {
	c.handoff.Lock()
	defer func() {
		c.handoff.Unlock()
		wake(c.roleDue)
	}()
	if err := c.CheckLeading(); err != nil {
		return err
	}
	h, due, err := c.changeDue(c.id.ID, change)
	if err != nil || !due {
		return err
	}
	ctx, cancel := c.withTimeout(ctx, HandoffTimeout)
	defer cancel()
	peer, err := c.bringUpToDate(ctx, h)
	if err != nil {
		return err
	}
	if err := c.updateNode(c.id.ID, change); err != nil {
		return err
	}
	c.cfg.Log.Info("this node's change of its own record is written: confirming it with a peer", "peer", peer.ID)
	if err := c.confirmWith(ctx, h, peer); err != nil {
		return fmt.Errorf("%w: %w", ErrHandoffUnconfirmed, err)
	}
	return nil
}

// changeDue reports whether updateNode would write change of node id's
// record now: change accepts the record, and returns one that differs. It
// writes nothing, and returns the store it read, which this node holds.
func (c *Core) changeDue(id uuid.UUID, change nodeUpdate) (*holding, bool, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	h, err := c.writable()
	if err != nil {
		return nil, false, err
	}
	_, due, err := nodeChange(h.store, id, change)
	return h, due, err
}

// bringUpToDate merges h, the store this node holds, with a store peer that
// holds the data key, each in turn, until one merge succeeds, and returns
// that peer (spec §12, "Role changes", step 1). A peer holds the data key
// once h's store holds its wrap of it (holdsWrapFor): a peer without one is
// never eligible, and once this node hands off, no node may write one. A node
// just promoted or approved has none until this node's housekeeping writes
// it, which a later round sees.
//
// It tries every membership.Interval, until ctx ends: it then returns an
// error that satisfies errors.Is(err, ErrHandoffTimeout), joined with the
// last round's errors. An error reading h's store ends it at once.
func (c *Core) bringUpToDate(ctx context.Context, h *holding) (membership.PeerAddr, error) {
	tick := c.cfg.Clock.NewTicker(membership.Interval)
	defer tick.Stop()
	for {
		peers := c.storePeerAddrs()
		var errs []error
		var unwrapped []uuid.UUID
		for _, p := range peers {
			wrapped, err := holdsWrapFor(h, p.ID)
			if err != nil {
				return membership.PeerAddr{}, err
			}
			if !wrapped {
				unwrapped = append(unwrapped, p.ID)
				continue
			}
			err = c.mergeWith(ctx, h, p)
			if err == nil {
				return p, nil
			}
			errs = append(errs, err)
		}
		if len(peers) == 0 {
			errs = append(errs, errors.New("no leader-eligible peer is connected"))
		}
		if len(unwrapped) > 0 {
			err := fmt.Errorf("passed over nodes %v, which hold no wrap of the data key yet: a node just promoted or approved holds none until this node's housekeeping writes its wrap", unwrapped)
			if len(unwrapped) == len(peers) {
				err = fmt.Errorf("no leader-eligible peer holds the data key: %w", err)
			}
			errs = append(errs, err)
		}
		select {
		case <-ctx.Done():
			return membership.PeerAddr{}, fmt.Errorf("%w: %w", ErrHandoffTimeout, errors.Join(append(errs, context.Cause(ctx))...))
		case <-tick.C():
		}
	}
}

// holdsWrapFor reports whether h's store holds a live wrap of the current
// data key for node: once node holds it, it holds the data key (spec §8).
func holdsWrapFor(h *holding, node uuid.UUID) (bool, error) {
	dk, err := h.keyring.Current(h.store)
	if err != nil {
		return false, fmt.Errorf("daemon: the data key this node leads with: %w", err)
	}
	_, ok, err := h.store.Get(store.Key{Kind: store.KindKeyWrap, ID: records.KeyWrapID(dk.ID, node)})
	if err != nil {
		return false, fmt.Errorf("daemon: read the wrap of the data key for node %s: %w", node, err)
	}
	return ok, nil
}

// confirmWith merges h, the store this node holds, with peer, which pushes
// this node's change of its own record to it, until peer confirms that it
// holds it (confirmedBy). It tries every membership.Interval, until ctx
// ends: it is then an error, which joins the last try's.
func (c *Core) confirmWith(ctx context.Context, h *holding, peer membership.PeerAddr) error {
	tick := c.cfg.Clock.NewTicker(membership.Interval)
	defer tick.Stop()
	for {
		err := c.mergeWith(ctx, h, peer)
		if confirmedBy(err) {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, context.Cause(ctx))
		case <-tick.C():
		}
	}
}

// errTimedOut is the cause with which a context of withTimeout ends at its
// timeout.
var errTimedOut = errors.New("daemon: timed out")

// withTimeout returns a copy of ctx that ends d from now on this node's clock,
// with the cause errTimedOut, and the function that releases it, which must
// be called.
func (c *Core) withTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	timer := c.cfg.Clock.NewTicker(d)
	go func() {
		defer timer.Stop()
		select {
		case <-timer.C():
			cancel(fmt.Errorf("%w after %v", errTimedOut, d))
		case <-ctx.Done():
		}
	}()
	return ctx, func() { cancel(nil) }
}

// Leave takes this node out of its cluster (spec §12, "Leaving and
// removal"). The cluster first records it as REMOVED, under both rules of
// spec §12: a node that leads removes itself after a hand-off (handOff), and
// any other asks the leader to (join.Leave). Leave then returns nil, and Run
// stops and removes the node's containers, then deletes its cluster files,
// and ends with ErrNodeRemoved (removed). A leader
// whose removal is written, but not confirmed by the peer it handed off to,
// returns ErrHandoffUnconfirmed: it keeps its files until a peer confirms
// the removal, and then Run ends so; a hand-off that brought no peer up to
// date leaves the node a member, and returns ErrHandoffTimeout. Asked to leave
// again, such a node, which no longer leads, its own record being REMOVED,
// asks the leader as any other does; if none can be reached, it returns
// ErrHandoffUnconfirmed again, as its removal is still written and not
// confirmed (removalWritten).
//
// Without force, the charge of each container with Cluster folders whose copy
// in charge is this node's first moves to another copy, which takes the calls
// this node's copy holds before it starts in charge. A leader moves it itself
// (removeNode). Any other node asks the leader to (join.MoveClusterFoldersOff)
// before it asks to leave, as a member still: it departs only once the leader
// answers that the charge moved, so until then it follows the store, which
// moves it, and its services serve its copies to the new copies in charge. A
// charge that doesn't move leaves the node a member, and Leave returns an error
// that wraps a *join.NotMovedError; any other failure of that ask says its own
// cause (movesOffError). With force, the node doesn't wait for the moves.
//
// If no leader answers, Leave returns an error that satisfies errors.Is(err,
// ErrNoLeaderAnswered), and the node keeps its files. Whether
// the cluster records it as REMOVED it cannot tell: a leader may have
// written the removal and its answer been lost. With force, the node
// deletes its files anyway, when the leader cannot be reached or its own
// hand-off does not complete, and logs, at Warn, that it is to be removed on
// the web page, where it shows as offline until then: forced is then true.
// On the last leader-eligible node, Leave is refused with ErrLastEligible
// unless destroyCluster is set: the node then deletes its cluster files
// without asking anyone, which ends the cluster. destroyCluster on any other
// node is ErrNotLastEligible.
//
// Leave holds the node's role while it runs, as WithStore does (roleMu): a
// caller that Run does not drain, it uses the store throughout a hand-off.
// So the end of a removed node (removed), which its own REMOVED record may
// bring about before the hand-off confirms it, waits for Leave, and the
// node's files stay until Leave has returned. Nothing Leave calls takes
// roleMu.
func (c *Core) Leave(ctx context.Context, force, destroyCluster bool) (forced bool, err error) {
	c.requireMember("Leave")
	c.roleMu.RLock()
	defer c.roleMu.RUnlock()
	last, err := c.lastEligible()
	switch {
	case err != nil:
		return false, err
	case last && !destroyCluster:
		return false, fmt.Errorf("daemon: leave: leaving would end the cluster, and needs destroyCluster: %w", ErrLastEligible)
	case last:
		c.depart()
		c.leave(fmt.Errorf("%w: it was the last leader-eligible node, and destroyed the cluster", errLeft))
		return false, nil
	case destroyCluster:
		return false, ErrNotLastEligible
	}
	if c.IsLeader() {
		c.depart()
		// The role watch deletes the files once a peer confirms the removal.
		err = c.removeNode(ctx, c.id.ID, force)
		unreachable := errors.Is(err, ErrHandoffTimeout) || errors.Is(err, ErrHandoffUnconfirmed)
		if !force || !unreachable {
			if err != nil && !errors.Is(err, ErrHandoffUnconfirmed) {
				c.stay() // its removal wasn't written
			}
			return false, err
		}
	} else {
		if !force && !c.removalWritten() {
			if err := join.MoveClusterFoldersOff(ctx, c.leaderFirst(), c.peerClient); err != nil && !errors.Is(err, transport.ErrRemoved) {
				return false, movesOffError(ctx, err)
			}
		}
		c.depart()
		err = join.Leave(ctx, c.id.ID, force, c.leaderFirst(), c.peerClient)
		switch {
		case err == nil, errors.Is(err, transport.ErrRemoved):
			c.leave(fmt.Errorf("%w: the leader recorded it as REMOVED", errLeft))
			return false, nil
		case errors.Is(err, join.ErrNotMoved):
			c.stay()
			return false, err
		case !force && c.removalWritten():
			return false, fmt.Errorf("%w: this node's removal is written in its store, and no peer could be reached to confirm it: %w", ErrHandoffUnconfirmed, err)
		case !force:
			c.stay()
			return false, fmt.Errorf("%w: no member confirmed this node's removal, and it cannot tell whether the cluster records it: it keeps its files, and may be asked to leave again (force deletes its files anyway): %w", ErrNoLeaderAnswered, err)
		}
	}
	c.cfg.Log.Warn("this node left its cluster with no member confirming that the cluster records it as REMOVED: remove it on the web page, where it shows as offline until then", "id", c.id.ID, "err", err)
	c.leave(fmt.Errorf("%w: it was forced out, with no member confirming its removal", errLeft))
	return true, nil
}

// movesOffError is the error of a leave whose ask for the charge of its
// containers with Cluster folders to move (join.MoveClusterFoldersOff) failed
// with err, other than as the node is removed, by its own cause; the node is
// still a member. The leader's refusal as it didn't move (join.NotMovedError)
// is as it is; a leave that ended first, as when its caller went away, is its
// context's error; the leader's refusal of another kind (join.RefusedError)
// keeps its code; and otherwise no leader answered (ErrNoLeaderAnswered).
func movesOffError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, join.ErrNotMoved):
		return err
	case ctx.Err() != nil:
		return fmt.Errorf("daemon: leave cancelled, so this node is still a member: %w", err)
	}
	if refused, ok := errors.AsType[*join.RefusedError](err); ok {
		return fmt.Errorf("daemon: leave: this node is still a member: %w", refused)
	}
	return fmt.Errorf("%w: no leader answered to move this node's containers with Cluster folders off it first, so it is still a member (force deletes its files anyway): %w", ErrNoLeaderAnswered, err)
}

// removalWritten reports whether the store this node holds records the
// node itself as REMOVED, as the hand-off of a leader that leaves writes it
// before a peer confirms it. The role watch keeps asking a peer to confirm
// it, and ends the node once one does (watchRole). A worker holds no store.
func (c *Core) removalWritten() bool {
	state, _, ok := c.view.ownState()
	return ok && state == pb.NodeState_NODE_STATE_REMOVED && c.holdsStore()
}

// lastEligible reports whether this node is the last leader-eligible node in
// the store it holds (checkNotLastEligible). A worker, which holds no store,
// is not leader-eligible at all.
func (c *Core) lastEligible() (bool, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	h := c.held.Load()
	if h == nil {
		return false, nil
	}
	err := checkNotLastEligible(h.store, c.id.ID)
	if errors.Is(err, ErrLastEligible) {
		return true, nil
	}
	return false, err
}

// depart marks this node departing (Core.departing), as Leave asks the
// cluster to remove it, and wakes what stands down while it is: the
// replicator, or a worker's followMembers.
func (c *Core) depart() {
	c.departing.Store(true)
	wake(c.viewChanged)
}

// stay ends departing, as Leave finds that the cluster did not remove this
// node, which is a member still, and wakes what takes up its work again.
func (c *Core) stay() {
	c.departing.Store(false)
	wake(c.viewChanged)
}

// leave ends this node's membership with cause, which satisfies
// errors.Is(cause, errLeft): Run's leaving task ends the run with it, and Run
// stops and removes the node's containers, then deletes its cluster files
// (removed). A cause already waiting wins.
func (c *Core) leave(cause error) {
	select {
	case c.leaving <- cause:
	default:
	}
}

// leaderFirst are the members to ask a call that only the leader answers
// (join.Renew, join.Leave): the leader, if this node knows it and its
// address, then every member whose address the table knows.
func (c *Core) leaderFirst() []membership.PeerAddr {
	var peers []membership.PeerAddr
	if leader, addr, ok := c.LeaderAddr(); ok && addr != "" {
		peers = append(peers, membership.PeerAddr{ID: leader, Addr: addr})
	}
	return append(peers, c.table.KnownAddrs()...)
}
