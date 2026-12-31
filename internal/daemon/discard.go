package daemon

import (
	"context"
	"fmt"

	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/replication"
	"github.com/szatmary/homestead/internal/store"
)

// Records a node discards (spec §12). A node discards records of its store in
// two cases, and loses them unless a peer holds them:
//   - its clock was ahead, and it replaces its store with a peer's copy
//     (resync): it loses the records stamped in the future;
//   - it is demoted, and deletes its store (demoteWith): it may lose records
//     it wrote that no store peer is known to hold, as when it led its own
//     side of a split. No peer takes records from a node set to never, so
//     the loss is logged, not prevented.
//
// Either way it logs, at Warn, how many it discards, then the kind and ID of
// each (logDiscarded).
//
// What a node knows its store peers hold of its writes comes from its own
// merges with them (mergeWith), the one exchange whose success tells it: the
// live stream carries no acknowledgement, so a leader never learns what its
// followers applied. The store keeps it, as its merge mark
// (store.Store.MergeMark), so that a node knows it as it starts again: every
// record stamped by this node no later than the mark was in the store as a
// merge that succeeded read it, so the peer holds it, or a record that won
// against it. A resync sets the mark too (store.Store.Replace): its records
// are all a peer's.

// mergeWith merges h, the store this node holds, with peer
// (replication.MergeWith), and once the merge succeeds, advances the store's
// merge mark to the latest stamp of this node's clock as the merge began
// (store.Store.AdvanceMergeMark). Every merge this node makes goes through
// it. A crash before the mark is written leaves it lower, so it never says a
// peer holds what it may not.
func (c *Core) mergeWith(ctx context.Context, h *holding, peer membership.PeerAddr) error {
	began := c.stampedUpTo(h)
	if err := replication.MergeWith(ctx, h.store, h.hlc, peer.ID, c.peerClient(peer.Addr)); err != nil {
		return err
	}
	if err := h.store.AdvanceMergeMark(began); err != nil {
		return fmt.Errorf("daemon: the merge with node %s succeeded, but recording it in the store failed: %w", peer.ID, err)
	}
	return nil
}

// stampedUpTo returns the latest stamp of h's clock with no write under way
// (writeMu): every record this node stamped up to it is in h's store, and
// every record it stamps from here is stamped later, but for the releases it
// records as it leads (amendNode), which are no write to lose.
func (c *Core) stampedUpTo(h *holding) hlc.Stamp {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return h.hlc.Latest()
}

// unheldWrites returns the records of h's store that this node wrote, their
// stamps naming it, and that no store peer is known to hold: stamped after
// the store's merge mark. Deletion markers are among them.
//
// It leaves out this node's own node record, which is no write the node
// loses. The role watch demotes this node only once a store peer confirmed
// that it holds a record of this node that ends its eligibility
// (confirmedBy). Whatever that peer holds of this node is the cluster's
// record of it, and what this node's own copy may add, its hostname, the
// leader writes again at the node's next certificate renewal
// (join.Server.Reissue).
func (c *Core) unheldWrites(h *holding) ([]store.DigestEntry, error) {
	mark, err := h.store.MergeMark()
	if err != nil {
		return nil, err
	}
	digest, err := h.store.Digest()
	if err != nil {
		return nil, err
	}
	own := nodeKey(c.id.ID)
	var unheld []store.DigestEntry
	for _, d := range digest {
		if d.Stamp.Node == c.id.ID && d.Key != own && d.Stamp.Compare(mark) > 0 {
			unheld = append(unheld, d)
		}
	}
	return unheld, nil
}

// logDiscarded logs, at Warn, that this node discards records, why, which
// says what they are, and how many, then the kind and ID of each, one line
// each. It logs nothing for none.
func (c *Core) logDiscarded(why string, discarded []store.DigestEntry) {
	if len(discarded) == 0 {
		return
	}
	c.cfg.Log.Warn("this node discards records "+why, "count", len(discarded))
	for _, d := range discarded {
		c.cfg.Log.Warn("discarded a record "+why, "kind", d.Key.Kind, "id", d.Key.ID)
	}
}
