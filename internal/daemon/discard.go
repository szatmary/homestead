package daemon

import (
	"context"
	"sync"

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
// followers applied.

// mergeMark is how much of what this node wrote to a store its store peers
// are known to hold: every record stamped by this node no later than upTo,
// the latest stamp of its clock as its last merge that succeeded began
// (mergeWith). Such a record was in the store as the merge read it, so the
// peer holds it, or a record that won against it.
type mergeMark struct {
	mu   sync.Mutex
	upTo hlc.Stamp
}

// advance moves the mark up to s, unless it is there already.
func (m *mergeMark) advance(s hlc.Stamp) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.Compare(m.upTo) > 0 {
		m.upTo = s
	}
}

// covers reports whether a record this node wrote, stamped s, is known to be
// held by a store peer.
func (m *mergeMark) covers(s hlc.Stamp) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return s.Compare(m.upTo) <= 0
}

// mergeWith merges h, the store this node holds, with peer
// (replication.MergeWith), and once the merge succeeds, marks that peer
// holds what this node had written as it began (mergeMark). Every merge this
// node makes goes through it.
func (c *Core) mergeWith(ctx context.Context, h *holding, peer membership.PeerAddr) error {
	began := c.stampedUpTo(h)
	if err := replication.MergeWith(ctx, h.store, h.hlc, peer.ID, c.peerClient(peer.Addr)); err != nil {
		return err
	}
	h.merged.advance(began)
	return nil
}

// stampedUpTo returns the latest stamp of h's clock with no write under way
// (writeMu): every record this node stamped up to it is in h's store, and
// every record it stamps from here is stamped later.
func (c *Core) stampedUpTo(h *holding) hlc.Stamp {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return h.hlc.Latest()
}

// unheldWrites returns the records of h's store that this node wrote, their
// stamps naming it, and that no store peer is known to hold (mergeMark),
// deletion markers included. It leaves out this node's own node record: the
// role watch demotes this node only once a store peer confirmed that it holds
// a record of this node that ends its eligibility (confirmedBy), which is all
// that record says.
func (c *Core) unheldWrites(h *holding) ([]store.DigestEntry, error) {
	digest, err := h.store.Digest()
	if err != nil {
		return nil, err
	}
	own := nodeKey(c.id.ID)
	var unheld []store.DigestEntry
	for _, d := range digest {
		if d.Stamp.Node == c.id.ID && d.Key != own && !h.merged.covers(d.Stamp) {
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
