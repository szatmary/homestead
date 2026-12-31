package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// A node's own role changes as its own record does (spec §12, "Role
// changes", "Leaving and removal"):
//   - a worker whose member list ranks it is promoted: it creates its store
//     (takeMembers, promote);
//   - a node that holds a store, whose own record is NEVER, is demoted once
//     a store peer confirms that it holds that record (watchRole, demote);
//   - a node whose own record is REMOVED ends once a store peer confirms
//     the same, as a node refused as removed does (removed).
//
// Run makes each change between runs of the node's tasks, with nothing of
// the node running, so that its state in memory and its files change while
// no task or call reads them (roleChange). The files change in an order such
// that a crash at any point leaves files that NewCore accepts (priority.go).

// roleChange is the error with which a run of a node's tasks ends when the
// node's role must change, or its store be replaced or compacted: what the
// change needs is ready, and make completes the change, between runs.
type roleChange struct {
	what string // the change, as "promotion to leader-eligible"
	// make completes the change, with nothing of the node running. An error
	// ends Run. A promotion or demotion is then past the step that cannot be
	// undone, its rank or NEVER saved, and the node completes it as it starts
	// again (NewCore). A resync changes nothing that is not its single
	// transaction (store.Replace): the node starts again with the store it
	// had, and resyncs again. A compaction leaves the store's file as it was,
	// its compaction still due, or compacted (store.Compact): the node starts
	// again with it, and compacts it as it starts if it is still due.
	make func() error
}

func (r *roleChange) Error() string {
	return "daemon: " + r.what + " is due, between runs of the node's tasks"
}

// errPromotion wraps the error of a worker's promotion that failed: the
// worker runs on, and tries again (takeMembers).
var errPromotion = errors.New("daemon: promoting this worker to leader-eligible failed")

// errLeft is the end of this node's membership as the node itself finds it:
// a peer confirms that it holds this node's own record as REMOVED, or Leave
// ends the node. Run then deletes the node's cluster files (removed), as for
// a peer refusing it as removed (transport.ErrRemoved).
var errLeft = errors.New("daemon: this node has left its cluster")

// promote makes ready the files of a worker that list ranks, at priority
// (spec §12, "Worker to leader-eligible"). In order, it:
//  1. creates store.db, after removing one that a promotion that failed left,
//     and seeds it with the cluster's node records, with their stamps, which
//     list carries, and its workload, assignment, erase and share records too
//     (createStore): the checks of the node's peers, and its own of them,
//     read its store (records.CheckReplicator);
//  2. saves priority in node.json: from here the node holds a store, should
//     it start again, and NewCore removes members.json (isWorker).
//
// A step that fails undoes the one before it, and is an error. The
// roleChange it returns completes the promotion between runs, as NewCore
// would: the node opens the store and holds it, fills its keyring from it,
// deletes members.json, and restarts probation
// (membership.Eligibility.Restart). Once it runs again, its replicator
// merges with its store peers, and the leader's housekeeping writes its wrap
// of the data key: it is eligible once that wrap unwraps and its probation
// has passed. No key is sent to it directly.
func (c *Core) promote(list join.MemberList, priority pb.Priority) (*roleChange, error) {
	path := nodefiles.StorePath(c.cfg.DataDir)
	if _, err := removeIfThere(path); err != nil {
		return nil, fmt.Errorf("daemon: remove the store that a promotion that failed left: %w", err)
	}
	seed := slices.Concat(list.Records, list.Workloads, list.Assignments, list.Erase, list.Shares, list.ClusterFolders)
	if err := createStore(path, hlc.New(c.id.ID, c.cfg.Clock, hlc.Stamp{}), seed); err != nil {
		return nil, fmt.Errorf("daemon: create the store, with the cluster's node, workload, assignment, erase, share and cluster-folders records: %w", err)
	}
	if err := c.local.savePriority(priority); err != nil {
		err = fmt.Errorf("daemon: save this node's priority, %v: %w", priority, err)
		if rmErr := os.Remove(path); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("daemon: remove the store: %w", rmErr))
		}
		return nil, err
	}
	return &roleChange{what: "promotion to leader-eligible", make: func() error {
		s, stamps, err := c.openStore(c.id.ID)
		if err != nil {
			return err
		}
		c.cached = nil
		if err := c.hold(c.id, s, stamps); err != nil {
			return err
		}
		if _, err := removeIfThere(nodefiles.MembersPath(c.cfg.DataDir)); err != nil {
			return fmt.Errorf("remove the member list of a worker, which this node no longer is: %w", err)
		}
		c.eligibility.Restart()
		c.cfg.Log.Info("this node is leader-eligible now: it holds a store, and starts its probation", "priority", priority)
		return nil
	}}, nil
}

// createStore creates a store at path, holding recs, stamped by stamps
// (store.ApplyBatch), and closes it. A failure removes what it created.
func createStore(path string, stamps *hlc.Clock, recs []store.Record) error {
	s, err := store.Open(path)
	if err != nil {
		return err
	}
	err = errors.Join(s.ApplyBatch(stamps, recs), s.Close())
	if err == nil {
		return nil
	}
	if rmErr := os.Remove(path); rmErr != nil {
		err = errors.Join(err, fmt.Errorf("remove the store: %w", rmErr))
	}
	return err
}

// watchRole watches this node's own role, as h, the store it holds, records
// it, until ctx ends (spec §12):
//   - a record that is REMOVED ends the node once a store peer confirms
//     that it holds it (confirmOwnRecord): watchRole returns errLeft;
//   - a record that is NEVER demotes the node once a store peer confirms
//     the same: watchRole returns the demotion (demote);
//   - a record that ranks the node replaces its store with a peer's if its
//     clock was ahead: watchRole returns the resync (resyncIfAhead).
//
// It looks when the member view changes, a hand-off ends, the Table changes,
// and every membership.Interval, but never while a hand-off is under way:
// the hand-off makes the change, and confirms it, itself (handOff). A peer
// that refused this node's merge or follow as from no replicator is asked
// for this node's own record (learnOwnRecord), unless this node has asked
// the cluster to remove it (Core.departing), and its refusing this node as
// removed (transport.ErrRemoved) ends the run with that error, which ends
// the node. A look that fails is logged at Warn when the failures start or
// change, and the next that works at Info: the node runs on as it is
// meanwhile.
func (c *Core) watchRole(ctx context.Context, h *holding) error {
	tick := c.cfg.Clock.NewTicker(membership.Interval)
	defer tick.Stop()
	failures := failurelog.New[string](c.cfg.Log, slog.LevelWarn, "change")
	learning := failurelog.New[uuid.UUID](c.cfg.Log, slog.LevelWarn, "peer")
	for {
		tableChanged := c.table.OnChange()
		if err := c.lookAtRole(ctx, h, failures); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-c.roleDue:
		case <-tableChanged:
		case <-tick.C():
		case peer := <-c.refusals:
			if c.departing.Load() {
				continue // the refusal is the removal this node asked for
			}
			if err := c.learnOwnRecord(ctx, h, peer, learning); err != nil {
				return err
			}
		}
	}
}

// lookAtRole is one look of watchRole. It returns the *roleChange that ends
// the run, or errLeft, if either is due, and nil otherwise; any failure on
// the way it logs to failures, by the change it was for.
func (c *Core) lookAtRole(ctx context.Context, h *holding, failures *failurelog.Log[string]) error {
	select {
	case c.handoff <- struct{}{}:
	default:
		return nil // the hand-off wakes the watch as it ends
	}
	defer func() { <-c.handoff }()
	state, priority, ok := c.view.ownState()
	switch {
	case !ok:
		return nil
	case state == pb.NodeState_NODE_STATE_REMOVED:
		peer, err := c.confirmOwnRecord(ctx, h)
		if err != nil {
			failures.Failed("removal", "this node's own record is REMOVED, but no leader-eligible peer confirms it yet: it keeps its files, and tries again", err)
			return nil
		}
		return fmt.Errorf("%w: node %s holds its record as REMOVED", errLeft, peer.ID)
	case state == pb.NodeState_NODE_STATE_APPROVED && priority == pb.Priority_PRIORITY_NEVER:
		peer, err := c.confirmOwnRecord(ctx, h)
		if err != nil {
			failures.Failed("demotion", "this node's own record makes it a worker, but no leader-eligible peer confirms it yet: it keeps its store, and tries again", err)
			return nil
		}
		change, err := c.demote(ctx, h, peer)
		if err != nil {
			failures.Failed("demotion", "demoting this node to worker failed: it keeps its store, and tries again", err)
			return nil
		}
		return change
	case state == pb.NodeState_NODE_STATE_APPROVED:
		change, err := c.resyncIfAhead(ctx, h)
		switch {
		case err != nil:
			failures.Failed("resync", "this node's clock was ahead, and replacing its store with a peer's failed: it keeps its store, and tries again", err)
		case change != nil:
			return change
		default:
			failures.Recovered("resync", "this node's store needs no resync")
		}
	}
	return nil
}

// confirmOwnRecord finds a store peer that holds this node's own record as
// h, the store this node holds, does (confirmWithAny, confirmedBy), and
// returns it. It is an error if none does.
func (c *Core) confirmOwnRecord(ctx context.Context, h *holding) (membership.PeerAddr, error) {
	peers := c.storePeerAddrs()
	if len(peers) == 0 {
		return membership.PeerAddr{}, errors.New("daemon: no leader-eligible peer is connected")
	}
	return c.confirmWithAny(ctx, h, peers, confirmedBy)
}

// confirmWithAny merges h, the store this node holds, with each of peers in
// turn (mergeWith), until one confirms that it holds what h does, as confirms
// reads the merge's end, and returns that one. It is an error if none does.
func (c *Core) confirmWithAny(ctx context.Context, h *holding, peers []membership.PeerAddr, confirms func(error) bool) (membership.PeerAddr, error) {
	var errs []error
	for _, p := range peers {
		err := c.mergeWith(ctx, h, p)
		if confirms(err) {
			return p, nil
		}
		errs = append(errs, err)
	}
	return membership.PeerAddr{}, fmt.Errorf("daemon: no leader-eligible peer confirmed that it holds this node's records: %w", errors.Join(errs...))
}

// confirmedBy reports whether err, the end of a merge with a store peer that
// pushed this node's own record to it, confirms that the peer holds that
// record: the merge succeeded, or the peer refused it because its store holds
// this node's record already, as one that ends its eligibility: as no
// replicator (refusedAsNoReplicator), or as removed (transport.ErrRemoved).
func confirmedBy(err error) bool {
	return err == nil || refusedAsNoReplicator(err) || errors.Is(err, transport.ErrRemoved)
}

// refusedAsNoReplicator reports whether err is a peer's refusal of a call
// that carries store records, because the peer's store records this node as
// no replicator (replication.Server): PermissionDenied, from the peer.
func refusedAsNoReplicator(err error) bool {
	ce, ok := errors.AsType[*connect.Error](err)
	return ok && ce.IsRemote() && ce.Code() == connect.CodePermissionDenied
}

// storePeerAddrs returns the store peers (membership.Table.StorePeers) whose
// addresses the table knows: the connected, leader-eligible, non-skewed
// peers this node can call.
func (c *Core) storePeerAddrs() []membership.PeerAddr {
	var peers []membership.PeerAddr
	for _, id := range c.table.StorePeers() {
		if addr, ok := c.addressOf(id); ok {
			peers = append(peers, membership.PeerAddr{ID: id, Addr: addr})
		}
	}
	return peers
}

// demote makes ready the files of a node whose own record is NEVER, which
// peer, a store peer, confirmed that it holds (spec §12, "Leader-eligible to
// worker"), to replace h, the store it holds: it takes the member list that
// peer serves this node, as a worker takes it (join.MembersOf), and saves the
// files of a worker with it (demoteWith).
func (c *Core) demote(ctx context.Context, h *holding, peer membership.PeerAddr) (*roleChange, error) {
	list, err := join.MembersOf(ctx, c.id.ID, peer.ID, c.peerClient(peer.Addr))
	if err != nil {
		return nil, err
	}
	return c.demoteWith(h, list.Members, peer.ID)
}

// demoteWith is demote, with the member list that peer served this node,
// members, which must record this node as NEVER. In order, it:
//  1. logs the records of h's store that this node wrote and that no store
//     peer is known to hold (unheldWrites), which it loses with its store
//     (logDiscarded), as a node that led its own side of a split does
//     (spec §12, "A node demoted from the other side of a split");
//  2. saves members as members.json;
//  3. saves NEVER in node.json: from here the node is a worker, should it
//     start again, and NewCore removes store.db (isWorker).
//
// A step that fails is an error, and the node keeps its store. The
// roleChange it returns completes the demotion between runs: the node drops
// its store and keyring, closes and deletes store.db, and makes the list its
// member view. The leader's housekeeping deletes its wrap.
func (c *Core) demoteWith(h *holding, members []nodefiles.Member, peer uuid.UUID) (*roleChange, error) {
	if i := slices.IndexFunc(members, func(m nodefiles.Member) bool { return m.ID == c.id.ID }); i < 0 || members[i].Priority != pb.Priority_PRIORITY_NEVER {
		return nil, fmt.Errorf("daemon: the member list of node %s does not record this node as a worker", peer)
	}
	unheld, err := c.unheldWrites(h)
	if err != nil {
		return nil, fmt.Errorf("daemon: read the store, for the records this node wrote that no peer is known to hold: %w", err)
	}
	c.logDiscarded("that it wrote and that no leader-eligible peer is known to hold", unheld)
	if err := nodefiles.SaveMembers(c.cfg.DataDir, members); err != nil {
		return nil, err
	}
	if err := c.local.savePriority(pb.Priority_PRIORITY_NEVER); err != nil {
		return nil, fmt.Errorf("daemon: save this node's priority, NEVER: %w", err)
	}
	return &roleChange{what: "demotion to worker", make: func() error {
		h := c.release()
		for _, id := range c.view.set(members) {
			c.table.Forget(id)
		}
		c.cached = newMemberCache(c.cfg.DataDir, members, c.cfg.Log)
		if err := h.store.Close(); err != nil {
			return fmt.Errorf("close the store: %w", err)
		}
		if err := os.Remove(nodefiles.StorePath(c.cfg.DataDir)); err != nil {
			return fmt.Errorf("delete the store of a worker, which this node now is: %w", err)
		}
		c.cfg.Log.Info("this node is a worker now: it deleted its store", "confirmed_by", peer)
		return nil
	}}, nil
}

// refusedBy tells the role watch that peer refused this node's merge or
// follow with err, if err is a refusal as from no replicator: peer's store
// may record this node demoted, which this node's own does not yet. A
// refusal already waiting for the role watch makes this one wait no longer:
// the next will come at the next retry.
func (c *Core) refusedBy(peer uuid.UUID, err error) {
	if !refusedAsNoReplicator(err) {
		return
	}
	select {
	case c.refusals <- peer:
	default:
	}
}

// learnOwnRecord asks peer, which refused this node's merge or follow as
// from no replicator, for this node's own record, from the member list it
// serves this node (join.MembersOf), and stores it in h's store if it wins
// there (store.ApplyBatch). A leader stops replicating to a node it records
// as a worker, so the record that demotes a node reaches it this way; the
// store watch takes it in, and the role watch then demotes the node. The
// record is taken only from a peer that this node's store records as one it
// replicates with (records.CheckReplicator). A failure is logged to failures,
// by peer: the next refusal asks again. peer refusing this node as removed
// is no failure, but the end of its membership: learnOwnRecord returns that
// refusal (transport.ErrRemoved), and nil otherwise.
func (c *Core) learnOwnRecord(ctx context.Context, h *holding, peer uuid.UUID, failures *failurelog.Log[uuid.UUID]) error {
	err := c.takeOwnRecordFrom(ctx, h, peer)
	switch {
	case errors.Is(err, transport.ErrRemoved):
		return err
	case err != nil:
		failures.Failed(peer, "asking a peer that refused this node's records for this node's own record failed", err)
	default:
		failures.Recovered(peer, "asking a peer that refused this node's records for this node's own record works again")
	}
	return nil
}

// takeOwnRecordFrom is learnOwnRecord, less its log.
func (c *Core) takeOwnRecordFrom(ctx context.Context, h *holding, peer uuid.UUID) error {
	if err := records.CheckReplicator(h.store, peer); err != nil {
		return err
	}
	addr, ok := c.addressOf(peer)
	if !ok {
		return fmt.Errorf("daemon: the table knows no address of node %s", peer)
	}
	list, err := join.MembersOf(ctx, c.id.ID, peer, c.peerClient(addr))
	if err != nil {
		return err
	}
	own, ok := list.Own(c.id.ID)
	if !ok {
		return fmt.Errorf("daemon: the member list of node %s holds no record of this node", peer)
	}
	return h.store.ApplyBatch(h.hlc, []store.Record{own})
}

// removed ends this node as a member, which cause ended (spec §12, "How a
// removed node finds out"): with nothing of the node running, the reconciler
// included, it removes the node's containers (removeWorkloads) and its
// services container, with the services' data (removeServicesAndData),
// closes the store, deletes the node's cluster files (nodefiles.WipeCluster), and
// returns an error that satisfies errors.Is(err, ErrNodeRemoved), wrapping
// cause. It logs the end at Info if this node asked to leave (departing),
// and at Warn if another node removed it. The node is then uninitialized:
// the daemon starts it again as such, with a new Core (NewCore). An error
// deleting the files is joined to it: the node, still a member on disk, is
// refused as removed when it starts again, and removes its containers and
// deletes its files then.
func (c *Core) removed(cause error) error {
	// The containers first: a node stopped before its files are deleted is
	// still a member on disk, and removes them again as it is refused.
	c.removeWorkloads()
	c.removeServicesAndData()
	var errs []error
	if h := c.release(); h != nil {
		if err := h.store.Close(); err != nil {
			errs = append(errs, fmt.Errorf("daemon: close the store: %w", err))
		}
	}
	if err := nodefiles.WipeCluster(c.cfg.DataDir); err != nil {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w (%w), but deleting its cluster files failed: %w", ErrNodeRemoved, cause, errors.Join(errs...))
	}
	level := slog.LevelWarn // another node removed this one
	if c.departing.Load() {
		level = slog.LevelInfo // as this node asked (Leave)
	}
	c.cfg.Log.Log(context.Background(), level, "this node is no longer a member of its cluster: it deleted its cluster files, and is uninitialized", "cause", cause)
	return fmt.Errorf("%w: %w", ErrNodeRemoved, cause)
}
