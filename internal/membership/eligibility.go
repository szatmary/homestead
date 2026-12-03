package membership

import (
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/clock"
)

// Eligibility decides whether this node may lead (spec section 12,
// "Eligibility and probation"). A node is eligible when it is ranked, its
// probation has passed, it has merged with every store peer, and it is not
// waiting to resync after a clock correction.
type Eligibility struct {
	clock clock.Clock

	mu            sync.Mutex
	probationFrom time.Time
	exempt        bool // init's waiver of probation, until Restart
	resyncPending bool
	merged        map[uuid.UUID]bool
}

// NewEligibility starts probation now, at daemon start.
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

// Restart starts probation again from now, as after a resync or on becoming
// ranked. It ends init's exemption: the store is no longer one that nobody
// else holds.
func (e *Eligibility) Restart() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.probationFrom = e.clock.Now()
	e.exempt = false
}

// Eligible reports whether this node may lead. ranked is whether its priority
// is other than NEVER, and probation is the cluster's probation period.
// storePeers are the connected, ranked, non-skewed peers, as Table.StorePeers
// gives them: this node must have merged with every one of them.
func (e *Eligibility) Eligible(ranked bool, probation time.Duration, storePeers []uuid.UUID) bool {
	if !ranked {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.resyncPending {
		return false
	}
	if !e.exempt && e.clock.Now().Sub(e.probationFrom) < probation {
		return false
	}
	for _, p := range storePeers {
		if !e.merged[p] {
			return false
		}
	}
	return true
}
