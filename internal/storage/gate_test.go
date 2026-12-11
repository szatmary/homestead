package storage

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/clock"
)

// gateTest is a gate on storage node self, which keeps one record for
// container db; a and b are two other nodes.
type gateTest struct {
	gate       *Gate
	clock      *clock.Fake
	record     uuid.UUID
	self, a, b uuid.UUID
}

func newGateTest(t *testing.T) *gateTest {
	t.Helper()
	g := &gateTest{clock: clock.NewFake(time.Now()), record: uuid.New(), self: uuid.New(), a: uuid.New(), b: uuid.New()}
	g.gate = NewGate(g.self, g.clock)
	return g
}

// assign sets the view: the record, its container assigned to node.
func (g *gateTest) assign(node uuid.UUID) {
	g.gate.SetView(View{
		Folders:  map[uuid.UUID]Folder{g.record: {ID: g.record, Container: "db", Created: []string{"/data"}}},
		Assigned: map[string]uuid.UUID{"db": node},
	})
}

// held claims the record for node, and fails the test unless it is granted.
func (g *gateTest) held(t *testing.T, node uuid.UUID) *hold {
	t.Helper()
	got, err := g.gate.claim(g.record, node)
	if err != nil || got.hold == nil {
		t.Fatalf("claim by the assigned node = %+v, %v; want it granted", got, err)
	}
	return got.hold
}

// waits fails the test unless node's claim waits for holder.
func (g *gateTest) waits(t *testing.T, node, holder uuid.UUID) {
	t.Helper()
	got, err := g.gate.claim(g.record, node)
	if err != nil || got.hold != nil || got.holder != holder {
		t.Fatalf("claim = %+v, %v; want it to wait for %s", got, err, holder)
	}
}

func TestGateServesAssignedOnly(t *testing.T) {
	g := newGateTest(t)
	g.gate.SetLocal(nil)
	g.assign(g.a)
	if _, err := g.gate.claim(g.record, g.b); !errors.Is(err, errNotAssigned) {
		t.Fatalf("claim by a node not assigned = %v, want %v", err, errNotAssigned)
	}
	if _, err := g.gate.claim(uuid.New(), g.a); !errors.Is(err, errNotAssigned) {
		t.Fatalf("claim of a record this node doesn't keep = %v, want %v", err, errNotAssigned)
	}
	h := g.held(t, g.a)
	if err := g.gate.holding(h); err != nil {
		t.Fatalf("the holder may not call: %v", err)
	}
	if _, ok := g.gate.callable(g.record, g.b); ok {
		t.Fatal("a node that holds nothing may call")
	}
}

// When the container moves, the old holder keeps the record, and may call,
// until its hold ends; the new node waits.
func TestGateWaitsForOldHolder(t *testing.T) {
	g := newGateTest(t)
	g.gate.SetLocal(nil)
	g.assign(g.a)
	h := g.held(t, g.a)
	changed := g.gate.changes()
	g.assign(g.b)
	select {
	case <-changed:
	default:
		t.Fatal("a new view did not signal a change")
	}
	g.waits(t, g.b, g.a)
	if err := g.gate.holding(h); err != nil {
		t.Fatalf("the old holder may not call while the new node waits: %v", err)
	}
}

func TestGateTakesOverAfter30s(t *testing.T) {
	g := newGateTest(t)
	g.gate.SetLocal(nil)
	g.assign(g.a)
	h := g.held(t, g.a)
	g.assign(g.b)

	g.clock.Advance(29 * time.Second)
	g.waits(t, g.b, g.a)
	if err := g.gate.holding(h); err != nil {
		t.Fatalf("29 seconds after the move, the old holder may not call: %v", err)
	}

	changed := g.gate.changes()
	g.clock.Advance(time.Second)
	select {
	case <-changed:
	case <-time.After(patience):
		t.Fatal("the takeover moment did not signal a change")
	}
	if err := g.gate.holding(h); !errors.Is(err, errMoved) {
		t.Fatalf("30 seconds after the move, the old holder's hold = %v, want %v", err, errMoved)
	}
	g.held(t, g.b)
	if _, ok := g.gate.callable(g.record, g.a); ok {
		t.Fatal("the old holder may call once taken over")
	}
}

func TestGateEndedHoldFreesAtOnce(t *testing.T) {
	g := newGateTest(t)
	g.gate.SetLocal(nil)
	g.assign(g.a)
	h := g.held(t, g.a)
	g.assign(g.b)
	g.waits(t, g.b, g.a)
	g.gate.release(h)
	g.held(t, g.b)
}

// This node's own storage client is never taken over: it holds until the
// node learns it has let go.
func TestGateNeverForcesLocalHolder(t *testing.T) {
	g := newGateTest(t)
	g.gate.SetLocal(nil)
	g.assign(g.self)
	if holder, ok := g.gate.ClaimLocal(g.record); !ok || holder != g.self {
		t.Fatalf("ClaimLocal by the assigned node = %s, %v; want it granted", holder, ok)
	}
	g.assign(g.b)
	g.clock.Advance(10 * time.Minute)
	g.waits(t, g.b, g.self)

	g.gate.SetLocal(nil)
	g.held(t, g.b)
}

// A daemon that restarts serves no one until it has learned what its own
// storage client holds: that may be a record assigned away.
func TestGateRefusesUntilLocalKnown(t *testing.T) {
	g := newGateTest(t)
	g.assign(g.b)
	if _, err := g.gate.claim(g.record, g.b); !errors.Is(err, errNotReady) {
		t.Fatalf("claim before SetLocal = %v, want %v", err, errNotReady)
	}
	g.assign(g.self)
	if holder, ok := g.gate.ClaimLocal(g.record); ok {
		t.Fatalf("ClaimLocal before SetLocal = %s, granted; want it refused", holder)
	}

	g.assign(g.b)
	g.gate.SetLocal([]uuid.UUID{g.record})
	g.waits(t, g.b, g.self)
}

func TestGateFolderLeavingViewEndsHolds(t *testing.T) {
	g := newGateTest(t)
	g.gate.SetLocal(nil)
	g.assign(g.a)
	h := g.held(t, g.a)
	g.gate.SetView(View{})
	if err := g.gate.holding(h); !errors.Is(err, errLeft) {
		t.Fatalf("a hold on a record that left the view = %v, want %v", err, errLeft)
	}
	if _, err := g.gate.claim(g.record, g.a); !errors.Is(err, errNotAssigned) {
		t.Fatalf("claim of a record that left the view = %v, want %v", err, errNotAssigned)
	}
}
