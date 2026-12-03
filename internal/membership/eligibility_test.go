package membership

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/clock"
)

// probation is the default probation period, a cluster setting.
const probation = 60 * time.Second

func TestEligibleNeedsProbation(t *testing.T) {
	clk := clock.NewFake(start)
	e := NewEligibility(clk)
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
	e := NewEligibility(clk)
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
	e.ForgetMerged(a)
	if e.Eligible(true, probation, []uuid.UUID{a, b}) {
		t.Error("eligible after a disconnected and came back, before merging with it again")
	}
	if !e.Eligible(true, probation, []uuid.UUID{b}) {
		t.Error("not eligible once the unmerged peer is no longer a store peer")
	}
}

func TestInitExemption(t *testing.T) {
	e := NewEligibility(clock.NewFake(start))
	e.ExemptInit()
	if !e.Eligible(true, probation, nil) {
		t.Error("the node that ran init is not eligible at once")
	}
}

func TestInitExemptionWaivesOnlyProbation(t *testing.T) {
	e := NewEligibility(clock.NewFake(start))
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
}

func TestResyncPendingBlocksEligibility(t *testing.T) {
	clk := clock.NewFake(start)
	e := NewEligibility(clk)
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
	e := NewEligibility(clk)
	clk.Advance(probation)
	if e.Eligible(false, probation, nil) {
		t.Error("a worker (no rank) is eligible")
	}
}

func TestRestartRestartsProbation(t *testing.T) {
	clk := clock.NewFake(start)
	e := NewEligibility(clk)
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
	e := NewEligibility(clk)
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
