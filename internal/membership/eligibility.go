package membership

import (
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/clock"
)

// Eligibility decides whether this node may lead (spec section 12,
// "Eligibility and probation"). A node is eligible while it is ranked, its
// probation has passed, it is not waiting to resync after a clock
// correction, and it holds the cluster's data key; and it becomes eligible
// only once it has also merged with every store peer. A node that is
// eligible stays so while it merges with a store peer that connects later.
type Eligibility struct {
	clock clock.Clock

	mu            sync.Mutex
	probationFrom time.Time
	exempt        bool // init's waiver of probation, until Restart
	resyncPending bool
	holdsKey      bool
	merged        map[uuid.UUID]bool
	// eligible is what Eligible last decided: once it is true, the merges
	// with the store peers no longer gate the node, until another condition
	// fails, or Restart.
	eligible bool
}

// NewEligibility starts probation now, at daemon start. The node holds no
// data key until SetHoldsKey says it does.
func NewEligibility(c clock.Clock) *Eligibility {
	return &Eligibility{clock: c, probationFrom: c.Now(), merged: map[uuid.UUID]bool{}}
}

// ExemptInit waives probation for the node that ran init, which has nothing
// to sync with. It waives only probation, and only for this process: the
// exemption is not stored, and Restart ends it.
func (e *Eligibility) ExemptInit() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.exempt = true
}

// MarkMerged records that this node has completed a store merge with peer.
func (e *Eligibility) MarkMerged(peer uuid.UUID) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.merged[peer] = true
}

// ForgetMerged forgets the merge with peer, when it disconnects: the two
// merge again when it reconnects.
func (e *Eligibility) ForgetMerged(peer uuid.UUID) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.merged, peer)
}

// SetResyncPending records whether this node is waiting to replace its store
// with a fresh copy after a clock correction.
func (e *Eligibility) SetResyncPending(p bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.resyncPending = p
}

// SetHoldsKey records whether this node holds the cluster's data key: its
// own wrap of the current data key unwraps (spec section 8). A leader
// without it could neither sign certificates nor wrap the key for anyone,
// and nothing could repair that, so a node that does not hold it is never
// eligible. The node that ran init made the key, so it holds it.
func (e *Eligibility) SetHoldsKey(held bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.holdsKey = held
}

// Restart starts probation again from now, as after a resync or on becoming
// ranked, ends the node's eligibility, and forgets every merge: the node
// holds a new store, which must merge with each store peer again before it
// is eligible. It ends init's exemption: the store is no longer one that
// nobody else holds.
func (e *Eligibility) Restart() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.probationFrom = e.clock.Now()
	e.exempt = false
	e.eligible = false
	clear(e.merged)
}

// Eligible decides whether this node may lead now, and reports it. ranked is
// whether its priority is other than NEVER, and probation is the cluster's
// probation period. storePeers are the connected, ranked, non-skewed peers,
// as Table.StorePeers gives them.
//
// The merges with storePeers gate only the node's becoming eligible (spec
// section 12, "Eligibility and probation"): a node that was not eligible
// when Eligible last decided becomes so only once it has merged with every
// one of them, but one that was stays eligible while it merges with a peer
// that has connected since, as one that joined or came back. So a join, or a
// peer's return, unseats no leader. Every other condition must hold at every
// call: a node that fails one is no longer eligible, and becomes so again
// only once it has merged with every store peer, as at first.
func (e *Eligibility) Eligible(ranked bool, probation time.Duration, storePeers []uuid.UUID) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.eligible = e.qualifies(ranked, probation) && (e.eligible || e.mergedWithAll(storePeers))
	return e.eligible
}

// qualifies reports whether every condition of eligibility holds but the
// merges with the store peers. e.mu must be held.
func (e *Eligibility) qualifies(ranked bool, probation time.Duration) bool {
	switch {
	case !ranked, e.resyncPending, !e.holdsKey:
		return false
	case e.exempt:
		return true
	}
	return e.clock.Now().Sub(e.probationFrom) >= probation
}

// mergedWithAll reports whether this node has merged with every one of
// storePeers. e.mu must be held.
func (e *Eligibility) mergedWithAll(storePeers []uuid.UUID) bool {
	for _, p := range storePeers {
		if !e.merged[p] {
			return false
		}
	}
	return true
}
