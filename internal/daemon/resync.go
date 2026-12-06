package daemon

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/replication"
	"github.com/szatmary/homestead/internal/store"
)

// A clock that was ahead (spec §12, "Clock skew"). A node whose clock ran
// ahead may hold records stamped in the future, which every peer would
// refuse, and which would win every merge. It can tell: its store's latest
// stamp is more than hlc.MaxDrift ahead of its wall clock
// (hlc.Clock.AheadOfWall). While that holds, its heartbeats say it is
// resyncing (heartbeatStatus), and its peers treat the pair as skewed. Once
// it is connected to a leader-eligible peer that is not resyncing, it
// discards its store, takes a copy of that peer's, and starts its probation
// again; a node with no such peer keeps its store and carries on, since
// nobody is there to disagree.

// aheadOfWall reports whether this node holds a store whose clock is ahead
// of the wall clock (hlc.Clock.AheadOfWall).
func (c *Core) aheadOfWall() bool {
	h := c.held.Load()
	return h != nil && h.hlc.AheadOfWall()
}

// resyncIfAhead returns the resync of h, the store this node holds, if its
// clock is ahead and a store peer, connected, leader-eligible, and not
// resyncing (membership.Table.StorePeers), is there to copy; and nil if not.
// It takes, while the node runs, a copy of the records of the first such
// peer that gives one (replication.Fetch), and this node is not eligible
// meanwhile (membership.Eligibility.SetResyncPending). The roleChange it
// returns replaces the store with that copy between runs (resync). An error
// means no peer gave a copy: the node keeps its store, and is eligible as it
// was.
func (c *Core) resyncIfAhead(ctx context.Context, h *holding) (*roleChange, error) {
	if !h.hlc.AheadOfWall() {
		return nil, nil
	}
	peers := c.storePeerAddrs()
	if len(peers) == 0 {
		return nil, nil
	}
	c.eligibility.SetResyncPending(true)
	var errs []error
	for _, p := range peers {
		recs, err := replication.Fetch(ctx, h.store, p.ID, c.peerClient(p.Addr))
		if err == nil {
			return &roleChange{what: "resync", make: func() error { return c.resync(h, p.ID, recs) }}, nil
		}
		errs = append(errs, err)
	}
	c.eligibility.SetResyncPending(false)
	return nil, fmt.Errorf("daemon: no leader-eligible peer gave a copy of its store: %w", errors.Join(errs...))
}

// resync replaces h's store with recs, the copy of peer's (spec §12, "A
// clock that was ahead"), with nothing of the node running. In order, it:
//  1. logs the records it discards that are stamped in the future
//     (hlc.Clock.Future): the writes this node made while its clock was
//     wrong, which are lost (logDiscarded);
//  2. replaces the store's records with recs, in one transaction
//     (store.Replace), stamped from here by a new clock, which starts from
//     the wall clock and recs, so that the node no longer stamps in the
//     future;
//  3. starts probation again (membership.Eligibility.Restart): the node
//     merges with its store peers, and waits out its probation, before it
//     may lead.
func (c *Core) resync(h *holding, peer uuid.UUID, recs []store.Record) error {
	digest, err := h.store.Digest()
	if err != nil {
		return fmt.Errorf("read the store, to log the records it discards: %w", err)
	}
	var future []store.DigestEntry
	for _, d := range digest {
		if h.hlc.Future(d.Stamp) {
			future = append(future, d)
		}
	}
	c.logDiscarded("that it wrote while its clock was ahead", future)
	if err := c.replaceStore(h, recs); err != nil {
		return fmt.Errorf("replace the store with the copy from node %s: %w", peer, err)
	}
	c.eligibility.SetResyncPending(false)
	c.eligibility.Restart()
	c.cfg.Log.Info("this node's clock was ahead: it replaced its store with a copy of a peer's, and starts its probation again", "peer", peer)
	return nil
}

// replaceStore replaces the records of h's store with recs (store.Replace),
// stamped from here by a new clock, which starts from the wall clock, and
// makes that clock the one h's writes are stamped by. Replace sets the
// store's merge mark to that clock's latest stamp, in the same transaction:
// every record of the store is then a copy of a peer's. It holds writeMu, so
// that no write comes between the two.
func (c *Core) replaceStore(h *holding, recs []store.Record) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	stamps := hlc.New(c.id.ID, c.cfg.Clock, hlc.Stamp{})
	if err := h.store.Replace(stamps, recs); err != nil {
		return err
	}
	c.held.Store(&holding{store: h.store, hlc: stamps, keyring: h.keyring})
	return nil
}
