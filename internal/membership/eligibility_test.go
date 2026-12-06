package membership

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/clock"
)

// probation is the default probation period, a cluster setting.
const probation = 60 * time.Second

// holding returns a new Eligibility, on clk, of a node that holds the
// cluster's data key: every rule but that one is left to the test.
func holding(clk clock.Clock) *Eligibility {
	e := NewEligibility(clk)
	e.SetHoldsKey(true)
	return e
}

func TestEligibleNeedsProbation(t *testing.T) {
	clk := clock.NewFake(start)
	e := holding(clk)
	clk.Advance(59 * time.Second)
	if e.Eligible(true, probation, nil) {
		t.Error("eligible 59s after start; probation lasts 60s")
	}
	clk.Advance(time.Second)
	if !e.Eligible(true, probation, nil) {
		t.Error("not eligible once probation has passed, with no store peers")
	}
}

func TestEligibleNeedsMergeWithEveryStorePeer(t *testing.T) {
	clk := clock.NewFake(start)
	e := holding(clk)
	clk.Advance(probation)

	if e.Eligible(true, probation, []uuid.UUID{a, b}) {
		t.Error("eligible before merging with either store peer")
	}
	e.MarkMerged(a)
	if e.Eligible(true, probation, []uuid.UUID{a, b}) {
		t.Error("eligible while store peer b is not merged")
	}
	e.MarkMerged(b)
	if !e.Eligible(true, probation, []uuid.UUID{a, b}) {
		t.Error("not eligible after merging with every store peer")
	}
}

// A store peer that is no longer one, as one that went down, holds back no
// node that is not yet eligible.
func TestEligibleNeedsNoMergeWithAPeerThatIsNoStorePeer(t *testing.T) {
	clk := clock.NewFake(start)
	e := holding(clk)
	clk.Advance(probation)
	e.MarkMerged(b)
	if e.Eligible(true, probation, []uuid.UUID{a, b}) {
		t.Error("eligible while store peer a is not merged")
	}
	if !e.Eligible(true, probation, []uuid.UUID{b}) {
		t.Error("not eligible once the unmerged peer is no longer a store peer")
	}
}

// The merge condition gates a node's becoming eligible, and only that (spec
// §12, "Eligibility and probation"): a node that is eligible stays eligible
// while it merges with a store peer that connects later, a new member or one
// that comes back, so a join, or a peer's return, unseats no leader.
func TestEligibleNodeStaysEligibleWhileItMergesWithAPeerThatConnectsLater(t *testing.T) {
	clk := clock.NewFake(start)
	e := holding(clk)
	clk.Advance(probation)
	e.MarkMerged(a)
	if !e.Eligible(true, probation, []uuid.UUID{a}) {
		t.Fatal("not eligible after merging with its one store peer")
	}
	if !e.Eligible(true, probation, []uuid.UUID{a, b}) {
		t.Error("an eligible node is not eligible once a new store peer connects, before it has merged with it")
	}
	e.ForgetMerged(a) // a went down
	if !e.Eligible(true, probation, []uuid.UUID{b}) {
		t.Error("an eligible node is not eligible once store peer a goes down, while it has yet to merge with b")
	}
	if !e.Eligible(true, probation, []uuid.UUID{a, b}) {
		t.Error("an eligible node is not eligible once a store peer comes back, before it has merged with it again")
	}
}

// The init node, eligible at once, stays eligible as the first member joins
// and connects, before the two have merged.
func TestInitNodeStaysEligibleAsTheFirstMemberConnects(t *testing.T) {
	e := holding(clock.NewFake(start))
	e.ExemptInit()
	if !e.Eligible(true, probation, nil) {
		t.Fatal("the node that ran init is not eligible at once")
	}
	if !e.Eligible(true, probation, []uuid.UUID{a}) {
		t.Error("the node that ran init is not eligible once the first member connects, before the two have merged")
	}
}

// A node that stops being eligible for a reason other than a merge becomes
// eligible again only once it has merged with every store peer, as a node
// does the first time: the merge condition gates each becoming eligible.
func TestNodeThatStopsBeingEligibleMergesAgainToBecomeEligible(t *testing.T) {
	for _, tc := range []struct {
		name   string
		end    func(*Eligibility) (ranked bool)
		resume func(*Eligibility) (ranked bool)
	}{
		{"unranked", func(*Eligibility) bool { return false }, func(*Eligibility) bool { return true }},
		{"waiting to resync", func(e *Eligibility) bool { e.SetResyncPending(true); return true }, func(e *Eligibility) bool { e.SetResyncPending(false); return true }},
		{"without the data key", func(e *Eligibility) bool { e.SetHoldsKey(false); return true }, func(e *Eligibility) bool { e.SetHoldsKey(true); return true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := clock.NewFake(start)
			e := holding(clk)
			clk.Advance(probation)
			e.MarkMerged(a)
			if !e.Eligible(true, probation, []uuid.UUID{a}) {
				t.Fatal("not eligible after merging with its one store peer")
			}
			if e.Eligible(tc.end(e), probation, []uuid.UUID{a, b}) {
				t.Fatalf("eligible while %s", tc.name)
			}
			ranked := tc.resume(e)
			if e.Eligible(ranked, probation, []uuid.UUID{a, b}) {
				t.Errorf("eligible again, once no longer %s, before merging with store peer b, which connected meanwhile", tc.name)
			}
			e.MarkMerged(b)
			if !e.Eligible(ranked, probation, []uuid.UUID{a, b}) {
				t.Errorf("not eligible again, once no longer %s, after merging with every store peer", tc.name)
			}
		})
	}
}

func TestInitExemption(t *testing.T) {
	e := holding(clock.NewFake(start))
	e.ExemptInit()
	if !e.Eligible(true, probation, nil) {
		t.Error("the node that ran init is not eligible at once")
	}
}

func TestInitExemptionWaivesOnlyProbation(t *testing.T) {
	e := holding(clock.NewFake(start))
	e.ExemptInit()
	if e.Eligible(true, probation, []uuid.UUID{a}) {
		t.Error("exempt node eligible before merging with a store peer")
	}
	if e.Eligible(false, probation, nil) {
		t.Error("exempt node eligible without a rank")
	}
	e.SetResyncPending(true)
	if e.Eligible(true, probation, nil) {
		t.Error("exempt node eligible while a resync is pending")
	}
	e.SetResyncPending(false)
	e.SetHoldsKey(false)
	if e.Eligible(true, probation, nil) {
		t.Error("exempt node eligible without the data key")
	}
}

func TestResyncPendingBlocksEligibility(t *testing.T) {
	clk := clock.NewFake(start)
	e := holding(clk)
	clk.Advance(probation)
	e.SetResyncPending(true)
	if e.Eligible(true, probation, nil) {
		t.Error("eligible while a resync is pending")
	}
	e.SetResyncPending(false)
	if !e.Eligible(true, probation, nil) {
		t.Error("not eligible once the resync is done")
	}
}

func TestUnrankedNeverEligible(t *testing.T) {
	clk := clock.NewFake(start)
	e := holding(clk)
	clk.Advance(probation)
	if e.Eligible(false, probation, nil) {
		t.Error("a worker (no rank) is eligible")
	}
}

func TestRestartRestartsProbation(t *testing.T) {
	clk := clock.NewFake(start)
	e := holding(clk)
	clk.Advance(probation)
	e.Restart()
	if e.Eligible(true, probation, nil) {
		t.Error("eligible right after probation restarted")
	}
	clk.Advance(probation)
	if !e.Eligible(true, probation, nil) {
		t.Error("not eligible once the restarted probation has passed")
	}
}

func TestRestartEndsInitExemption(t *testing.T) {
	clk := clock.NewFake(start)
	e := holding(clk)
	e.ExemptInit()
	e.Restart()
	if e.Eligible(true, probation, nil) {
		t.Error("eligible right after probation restarted, though init exempted it once")
	}
	clk.Advance(probation)
	if !e.Eligible(true, probation, nil) {
		t.Error("not eligible once the restarted probation has passed")
	}
}

// A node that does not hold the cluster's data key is never eligible (spec
// §12): a leader without it could neither sign certificates nor wrap the key
// for anyone. A new Eligibility does not hold it until told.
func TestEligibleNeedsTheDataKey(t *testing.T) {
	clk := clock.NewFake(start)
	e := NewEligibility(clk)
	clk.Advance(probation)
	if e.Eligible(true, probation, nil) {
		t.Error("eligible before it is told it holds the data key")
	}
	e.SetHoldsKey(true)
	if !e.Eligible(true, probation, nil) {
		t.Error("not eligible once it holds the data key")
	}
	e.SetHoldsKey(false)
	if e.Eligible(true, probation, nil) {
		t.Error("eligible after it no longer holds the data key")
	}
}

// Restart forgets every merge, and ends the node's eligibility: the store the
// node merged is not the one it holds now, so it merges with each store peer
// again before it is eligible once more.
func TestRestartForgetsMerges(t *testing.T) {
	clk := clock.NewFake(start)
	e := holding(clk)
	clk.Advance(probation)
	e.MarkMerged(a)
	if !e.Eligible(true, probation, []uuid.UUID{a}) {
		t.Fatal("not eligible after merging with its one store peer")
	}
	e.Restart()
	clk.Advance(probation)
	if e.Eligible(true, probation, []uuid.UUID{a}) {
		t.Error("eligible after a restart, though it has not merged with store peer a since")
	}
	e.MarkMerged(a)
	if !e.Eligible(true, probation, []uuid.UUID{a}) {
		t.Error("not eligible once it has merged with store peer a again")
	}
}
