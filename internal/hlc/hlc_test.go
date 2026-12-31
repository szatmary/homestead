package hlc

import (
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/szatmary/homestead/internal/clock"
)

var (
	t0   = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	node = uuid.MustParse("00000000-0000-0000-0000-00000000000a")
)

func TestNowIsMonotonicWhenWallClockStalls(t *testing.T) {
	c := New(node, clock.NewFake(t0), Stamp{})

	prev := c.Now()
	for range 2 {
		next := c.Now()
		if next.Compare(prev) <= 0 {
			t.Fatalf("stamp %v is not later than %v", next, prev)
		}
		prev = next
	}
	if prev.Wall != t0.UnixMilli() || prev.Node != node {
		t.Fatalf("stamp = %+v, want wall %d and node %v", prev, t0.UnixMilli(), node)
	}
}

func TestNowFollowsObservedStampWhenWallIsBehind(t *testing.T) {
	c := New(node, clock.NewFake(t0), Stamp{})
	ahead := t0.Add(5 * time.Minute).UnixMilli()

	if err := c.Observe(Stamp{Wall: ahead}); err != nil {
		t.Fatalf("Observe: %v", err)
	}

	got := c.Now()
	if got.Wall != ahead || got.Counter == 0 {
		t.Fatalf("Now() = %+v, want wall %d and counter > 0", got, ahead)
	}
}

func TestNowIsLaterThanObservedStampWithGreaterNode(t *testing.T) {
	c := New(node, clock.NewFake(t0), Stamp{})
	observed := Stamp{Wall: t0.UnixMilli(), Counter: 3, Node: uuid.MustParse("ffffffff-ffff-ffff-ffff-ffffffffffff")}

	if err := c.Observe(observed); err != nil {
		t.Fatalf("Observe: %v", err)
	}

	if got := c.Now(); got.Compare(observed) <= 0 {
		t.Fatalf("Now() = %+v is not later than observed %+v", got, observed)
	}
}

// After's stamp is the next after an old one, however late it is issued, so it
// is earlier than every later write's; and Now never issues it again.
func TestAfter(t *testing.T) {
	fake := clock.NewFake(t0)
	c := New(node, fake, Stamp{})
	old := Stamp{Wall: t0.UnixMilli(), Counter: 7, Node: uuid.MustParse("ffffffff-ffff-ffff-ffff-ffffffffffff")}
	if err := c.Observe(old); err != nil {
		t.Fatal(err)
	}
	want := Stamp{Wall: old.Wall, Counter: 8, Node: node}
	if got := c.After(old); got != want {
		t.Fatalf("After(%+v) = %+v, want %+v", old, got, want)
	}
	if got := c.Now(); got.Compare(want) <= 0 {
		t.Fatalf("Now() after it = %+v, want one later than %+v", got, want)
	}

	fake.Advance(time.Second)
	later := c.Now()
	if got := c.After(old); got != want {
		t.Errorf("After(%+v) a second later = %+v, want %+v", old, got, want)
	}
	if got := c.Latest(); got != later {
		t.Errorf("Latest() after it = %+v, want %+v still", got, later)
	}
}

func TestNowUsesWallClockWhenItAdvances(t *testing.T) {
	fake := clock.NewFake(t0)
	c := New(node, fake, Stamp{})
	c.Now()

	fake.Advance(time.Second)

	got := c.Now()
	if got.Wall != t0.Add(time.Second).UnixMilli() || got.Counter != 0 {
		t.Fatalf("Now() = %+v, want wall %d and counter 0", got, t0.Add(time.Second).UnixMilli())
	}
}

func TestObserveRefusesFuture(t *testing.T) {
	c := New(node, clock.NewFake(t0), Stamp{})
	before := c.Latest()

	err := c.Observe(Stamp{Wall: t0.Add(MaxDrift).UnixMilli() + 1})
	if !errors.Is(err, ErrFuture) {
		t.Fatalf("Observe = %v, want ErrFuture", err)
	}
	if c.Latest() != before {
		t.Fatalf("Latest() changed to %+v after a refused stamp", c.Latest())
	}

	if err := c.Observe(Stamp{Wall: t0.Add(MaxDrift).UnixMilli()}); err != nil {
		t.Fatalf("Observe at exactly MaxDrift = %v, want nil", err)
	}
}

func TestAheadOfWall(t *testing.T) {
	fake := clock.NewFake(t0)
	c := New(node, fake, Stamp{Wall: t0.Add(11 * time.Minute).UnixMilli()})

	if !c.AheadOfWall() {
		t.Fatal("AheadOfWall() = false, want true")
	}
	fake.Advance(2 * time.Minute)
	if c.AheadOfWall() {
		t.Fatal("AheadOfWall() = true after the wall clock caught up, want false")
	}
}

// Future marks a stamp more than MaxDrift ahead of the wall clock, as Observe
// refuses it, and follows the wall clock as it moves.
func TestFuture(t *testing.T) {
	fake := clock.NewFake(t0)
	c := New(node, fake, Stamp{})
	ahead := Stamp{Wall: t0.Add(MaxDrift).UnixMilli() + 1}
	if !c.Future(ahead) {
		t.Fatal("Future of a stamp past MaxDrift = false, want true")
	}
	if c.Future(Stamp{Wall: t0.Add(MaxDrift).UnixMilli()}) {
		t.Fatal("Future of a stamp at exactly MaxDrift = true, want false")
	}
	fake.Advance(time.Millisecond)
	if c.Future(ahead) {
		t.Fatal("Future = true after the wall clock caught up, want false")
	}
}

func TestNowPanicsWhenCounterIsExhausted(t *testing.T) {
	c := New(node, clock.NewFake(t0), Stamp{Wall: t0.UnixMilli(), Counter: math.MaxUint32})

	defer func() {
		if recover() == nil {
			t.Fatal("Now() did not panic on counter overflow")
		}
	}()
	c.Now()
}

func TestConcurrentUseIssuesDistinctStamps(t *testing.T) {
	fake := clock.NewFake(t0)
	c := New(node, fake, Stamp{})
	peer := uuid.MustParse("00000000-0000-0000-0000-00000000000b")
	const (
		issuers   = 4
		observers = 2
		perWorker = 500
	)

	issued := make([][]Stamp, issuers)
	var wg sync.WaitGroup
	for i := range issued {
		wg.Go(func() {
			for range perWorker {
				issued[i] = append(issued[i], c.Now())
			}
		})
	}
	for i := range observers {
		wg.Go(func() {
			for j := range perWorker {
				if err := c.Observe(Stamp{Wall: t0.UnixMilli() + int64(j), Counter: uint32(i), Node: peer}); err != nil {
					t.Errorf("Observe: %v", err)
					return
				}
			}
		})
	}
	wg.Go(func() {
		for range perWorker {
			fake.Advance(time.Millisecond)
		}
	})
	wg.Wait()

	seen := make(map[Stamp]bool, issuers*perWorker)
	for i, stamps := range issued {
		for j, s := range stamps {
			if seen[s] {
				t.Fatalf("stamp %+v issued twice", s)
			}
			seen[s] = true
			if j > 0 && s.Compare(stamps[j-1]) <= 0 {
				t.Fatalf("issuer %d: stamp %+v is not later than its previous %+v", i, s, stamps[j-1])
			}
		}
	}
}

func TestCompareOrder(t *testing.T) {
	low := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	high := uuid.MustParse("00000000-0000-0000-0000-000000000002")

	tests := []struct {
		name string
		a, b Stamp
		want int
	}{
		{"wall beats counter", Stamp{Wall: 2, Counter: 0, Node: low}, Stamp{Wall: 1, Counter: 9, Node: high}, 1},
		{"counter beats node", Stamp{Wall: 1, Counter: 2, Node: low}, Stamp{Wall: 1, Counter: 1, Node: high}, 1},
		{"node decides", Stamp{Wall: 1, Counter: 1, Node: low}, Stamp{Wall: 1, Counter: 1, Node: high}, -1},
		{"equal", Stamp{Wall: 1, Counter: 1, Node: low}, Stamp{Wall: 1, Counter: 1, Node: low}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.a.Compare(tt.b); got != tt.want {
				t.Fatalf("Compare = %d, want %d", got, tt.want)
			}
			if got := tt.b.Compare(tt.a); got != -tt.want {
				t.Fatalf("reverse Compare = %d, want %d", got, -tt.want)
			}
		})
	}
}

func TestIsZero(t *testing.T) {
	if !(Stamp{}).IsZero() {
		t.Fatal("zero stamp reported non-zero")
	}
	if (Stamp{Counter: 1}).IsZero() || (Stamp{Node: node}).IsZero() || (Stamp{Wall: 1}).IsZero() {
		t.Fatal("non-zero stamp reported zero")
	}
}
