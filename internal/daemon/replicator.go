package daemon

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/replication"
	"github.com/szatmary/homestead/internal/transport"
)

// replicate keeps h, the store this node holds, in step with its peers'
// (spec §13) until ctx ends:
//   - Merge on connect. It merges with every store peer (Table.StorePeers)
//     once the peer becomes one, and marks the merge done for eligibility.
//     A peer that sends a stamp too far ahead (hlc.ErrFuture) is marked
//     skewed. Any other failure is retried every membership.Interval.
//   - The live stream. While another node leads, it follows that node
//     (replication.Follow). A follow that ends in an error is restarted at
//     the next membership.Interval, or at once if the leader changes first.
//   - Hand-off. When this node stops leading, it merges again with every
//     store peer, whatever the state of its merge with the peer, replacing a
//     merge under way, which may have read what it pushes before the last
//     write. A leader stops streaming the moment it stops leading, so a
//     record it wrote just before, such as the change of a node record that
//     made another node leader, would otherwise reach its peers only when
//     they next connect. A write made while leading counts as having led
//     (Core.wroteLeading), so a node that began leading after the last look,
//     wrote, and was deposed before the next, hands off too.
//
// A node whose own record is missing from its store runs outside the
// cluster: it stops every merge and its follow, and starts none, until the
// record is back (Core.OwnRecordMissing). So does a node that has asked the
// cluster to remove it (Core.departing): a merge or follow that ends
// meanwhile, as its peers refuse it, is no failure. A peer that refuses a
// merge or the follow as from no replicator is reported to the role watch
// (refusedBy): its store may record this node demoted, which this node's
// own does not yet. A peer that refuses this node as removed
// (transport.ErrRemoved) ends replicate with that error, which ends the
// node, as the heartbeat runner's does.
//
// It looks again whenever the Table changes, the member view changes, a merge
// or a follow ends, and every membership.Interval. It returns nil once ctx
// ends.
func (c *Core) replicate(ctx context.Context, h *holding) error {
	ctx, cancel := context.WithCancel(ctx)
	r := newReplicator(ctx, c, h)
	defer r.wg.Wait()
	defer cancel()

	tick := c.cfg.Clock.NewTicker(membership.Interval)
	defer tick.Stop()
	for {
		tableChanged := c.table.OnChange()
		r.reconcile()
		select {
		case <-ctx.Done():
			return nil
		case <-tableChanged:
		case <-c.viewChanged:
		case e := <-r.ended:
			if errors.Is(e.err, transport.ErrRemoved) {
				return e.err
			}
			r.handle(e)
		case <-tick.C():
			r.retry()
		}
	}
}

// replicator is replicate's state. Only replicate's goroutine touches it;
// each merge and follow runs in a goroutine of its own, and reports how it
// ended on ended.
type replicator struct {
	core  *Core
	held  *holding
	ctx   context.Context
	ended chan ending
	wg    sync.WaitGroup

	merges  map[uuid.UUID]*run // by store peer: under way, done, or failed
	leading bool               // whether this node led at the last reconcile

	follow   *run      // the follow under way, if any
	pausedOn uuid.UUID // the leader whose follow failed, until the next tick

	failures *failurelog.Log[uuid.UUID] // of the merges, by peer
}

// newReplicator returns the replicator of c, which holds h, whose merges and
// follow run until ctx ends.
func newReplicator(ctx context.Context, c *Core, h *holding) *replicator {
	return &replicator{
		core: c, held: h, ctx: ctx, ended: make(chan ending), merges: map[uuid.UUID]*run{},
		failures: failurelog.New[uuid.UUID](c.cfg.Log, slog.LevelWarn, "peer"),
	}
}

// run is one merge or follow.
type run struct {
	peer   uuid.UUID
	cancel context.CancelFunc
	state  runState
}

type runState int

const (
	underWay runState = iota
	done
	failed
)

// ending is how a run ended.
type ending struct {
	run    *run
	follow bool
	err    error
}

// reconcile starts and stops merges and the follow to match the store peers
// and the leader as this node sees them now.
func (r *replicator) reconcile() {
	c := r.core
	if !c.view.holdsOwn() || c.departing.Load() {
		r.stopAll()
		return
	}
	peers := c.table.StorePeers()
	isPeer := make(map[uuid.UUID]bool, len(peers))
	for _, id := range peers {
		isPeer[id] = true
	}
	for id := range r.merges {
		if !isPeer[id] {
			r.drop(id)
		}
	}

	leader, ok := c.Leader()
	leading := ok && leader == c.id.ID
	wrote := c.wroteLeading.Swap(false)
	if (r.leading || wrote) && !leading {
		for id := range r.merges {
			r.startMerge(id)
		}
	}
	r.leading = leading
	for _, id := range peers {
		if r.merges[id] == nil {
			r.startMerge(id)
		}
	}

	want := uuid.Nil
	if ok && !leading {
		want = leader
	}
	if r.follow != nil && r.follow.peer != want {
		r.follow.cancel()
		r.follow = nil
	}
	if r.follow == nil && want != uuid.Nil && want != r.pausedOn {
		r.startFollow(want)
	}
}

// stopAll stops every merge and the follow, and forgets them.
func (r *replicator) stopAll() {
	for id := range r.merges {
		r.drop(id)
	}
	if r.follow != nil {
		r.follow.cancel()
		r.follow = nil
	}
	r.leading = false
}

// drop stops the merge with peer, which is no longer a store peer, and
// forgets it: the two merge again when it is one again.
func (r *replicator) drop(peer uuid.UUID) {
	if m := r.merges[peer]; m != nil {
		m.cancel()
		delete(r.merges, peer)
	}
	r.core.eligibility.ForgetMerged(peer)
}

// startMerge starts a merge with peer, in place of any run before it, which
// it stops. A peer whose address the table does not know cannot be called;
// the next reconcile tries again.
func (r *replicator) startMerge(peer uuid.UUID) {
	c := r.core
	if m := r.merges[peer]; m != nil {
		m.cancel()
		delete(r.merges, peer)
	}
	addr, ok := c.addressOf(peer)
	if !ok {
		return
	}
	m := r.start(peer, false, func(ctx context.Context) error {
		return c.mergeWith(ctx, r.held, membership.PeerAddr{ID: peer, Addr: addr})
	})
	r.merges[peer] = m
}

// startFollow starts following leader.
func (r *replicator) startFollow(leader uuid.UUID) {
	c := r.core
	addr, ok := c.addressOf(leader)
	if !ok {
		return
	}
	r.follow = r.start(leader, true, func(ctx context.Context) error {
		return replication.Follow(ctx, r.held.store, r.held.hlc, leader, c.peerClient(addr))
	})
}

// start runs fn against peer in a goroutine of its own, and reports how it
// ended.
func (r *replicator) start(peer uuid.UUID, follow bool, fn func(context.Context) error) *run {
	ctx, cancel := context.WithCancel(r.ctx)
	ru := &run{peer: peer, cancel: cancel}
	r.wg.Go(func() {
		defer cancel()
		err := fn(ctx)
		select {
		case r.ended <- ending{run: ru, follow: follow, err: err}:
		case <-r.ctx.Done():
		}
	})
	return ru
}

// handle records how a run ended. A run that has been stopped or replaced
// since is no longer this replicator's concern, nor is any while this node
// departs: the next look stops them all.
func (r *replicator) handle(e ending) {
	if r.core.departing.Load() {
		return
	}
	if e.follow {
		r.followEnded(e)
	} else {
		r.mergeEnded(e)
	}
}

func (r *replicator) mergeEnded(e ending) {
	c, peer := r.core, e.run.peer
	if r.merges[peer] != e.run {
		return
	}
	switch {
	case e.err == nil:
		e.run.state = done
		c.eligibility.MarkMerged(peer)
		r.failures.Recovered(peer, "merge with peer recovered")
	case errors.Is(e.err, hlc.ErrFuture):
		// The peer is skewed, so no longer a store peer. Dropping the
		// merge means that if its next heartbeat clears the mark before
		// it re-syncs, the next reconcile merges again, and marks it again.
		r.drop(peer)
		c.table.MarkSkewed(peer)
		r.failures.Failed(peer, "merge with peer refused its records as stamped too far ahead; marked it skewed", e.err)
	default:
		e.run.state = failed
		r.failures.Failed(peer, "merge with peer failed", e.err)
		c.refusedBy(peer, e.err)
	}
}

// followEnded records the end of the follow under way. Follow ends only in
// an error while its context lasts, and every one is logged: they are paced
// by membership.Interval, and a stream gives no sign that it works again.
func (r *replicator) followEnded(e ending) {
	if r.follow != e.run {
		return
	}
	r.follow = nil
	if e.err == nil { // its context ended
		return
	}
	leader := e.run.peer
	if errors.Is(e.err, hlc.ErrFuture) {
		r.core.table.MarkSkewed(leader)
	}
	r.core.refusedBy(leader, e.err)
	r.pausedOn = leader
	r.core.cfg.Log.Warn("following the leader failed", "leader", leader, "err", e.err)
}

// retry, every membership.Interval, lets failed merges and a failed follow
// start again.
func (r *replicator) retry() {
	for id, m := range r.merges {
		if m.state == failed {
			delete(r.merges, id)
		}
	}
	r.pausedOn = uuid.Nil
}
