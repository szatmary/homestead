package store

import (
	"cmp"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"testing"
	"testing/quick"

	"github.com/google/uuid"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/hlc"
)

var mergeNodes = []uuid.UUID{
	uuid.MustParse("00000000-0000-0000-0000-00000000000a"),
	uuid.MustParse("00000000-0000-0000-0000-00000000000b"),
	uuid.MustParse("00000000-0000-0000-0000-00000000000c"),
}

// genRecords returns n records over a small key space so keys collide. Each
// record gets a distinct Counter, so no two records share a stamp.
func genRecords(rng *rand.Rand, n int) []Record {
	kinds := []Kind{KindNode, KindSecret, KindSetting}
	records := make([]Record, n)
	for i := range records {
		deleted := rng.Intn(4) == 0
		r := Record{
			Key: Key{Kind: kinds[rng.Intn(len(kinds))], ID: fmt.Sprintf("id%d", rng.Intn(4))},
			Stamp: hlc.Stamp{
				Wall:    epoch.UnixMilli() - int64(rng.Intn(60))*1000,
				Counter: uint32(i),
				Node:    mergeNodes[rng.Intn(len(mergeNodes))],
			},
			Deleted: deleted,
			Sticky:  rng.Intn(5) == 0,
		}
		if !deleted {
			r.Value = []byte(fmt.Sprintf("v%d", i))
		}
		records[i] = r
	}
	return records
}

// applyAll applies records to s as one batch, in order.
func applyAll(t *testing.T, s *Store, c *hlc.Clock, records []Record) {
	t.Helper()
	if err := s.ApplyBatch(c, records); err != nil {
		t.Fatalf("ApplyBatch %+v: %v", records, err)
	}
}

func mergeStore(t *testing.T, records ...[]Record) (*Store, *hlc.Clock) {
	t.Helper()
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	for _, set := range records {
		applyAll(t, s, c, set)
	}
	return s, c
}

// state returns every record in s, markers included, in key order: the full
// state two converged replicas must agree on, values and deleted flags too.
// Values are plain, opened with s's sealer.
func state(t *testing.T, s *Store) []Record {
	t.Helper()
	out, err := s.NewerThan(nil) // a remote that holds nothing is sent everything
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(out, func(a, b Record) int {
		return cmp.Or(cmp.Compare(a.Key.Kind, b.Key.Kind), cmp.Compare(a.Key.ID, b.Key.ID))
	})
	return out
}

func TestMergeCommutative(t *testing.T) {
	prop := func(seed int64) bool {
		rng := rand.New(rand.NewSource(seed))
		records := genRecords(rng, 20)
		shuffled := slices.Clone(records)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		a, _ := mergeStore(t, records)
		b, _ := mergeStore(t, shuffled)
		return reflect.DeepEqual(state(t, a), state(t, b))
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 50}); err != nil {
		t.Fatal(err)
	}
}

func TestMergeIdempotent(t *testing.T) {
	prop := func(seed int64) bool {
		records := genRecords(rand.New(rand.NewSource(seed)), 20)
		once, _ := mergeStore(t, records)
		twice, _ := mergeStore(t, records, records)
		return reflect.DeepEqual(state(t, once), state(t, twice))
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 50}); err != nil {
		t.Fatal(err)
	}
}

func TestMergeAssociative(t *testing.T) {
	prop := func(seed int64) bool {
		rng := rand.New(rand.NewSource(seed))
		a, b, c := genRecords(rng, 10), genRecords(rng, 10), genRecords(rng, 10)
		// Counters repeat across the three sets, so make stamps distinct.
		for i := range b {
			b[i].Stamp.Counter += 100
		}
		for i := range c {
			c[i].Stamp.Counter += 200
		}

		left, _ := mergeStore(t, a, b, c) // (A∪B) then C

		right, rightClock := mergeStore(t, a) // A then (B∪C)
		bc, _ := mergeStore(t, b, c)
		merged, err := bc.NewerThan(nil)
		if err != nil {
			t.Fatal(err)
		}
		applyAll(t, right, rightClock, merged)

		return reflect.DeepEqual(state(t, left), state(t, right))
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 50}); err != nil {
		t.Fatal(err)
	}
}

func TestStickyBeatsLaterStamp(t *testing.T) {
	k := Key{KindNode, "n"}
	sticky := Record{Key: k, Value: []byte("removed"), Sticky: true, Stamp: hlc.Stamp{Wall: epoch.UnixMilli() - 3600_000, Node: testNode}}
	later := Record{Key: k, Value: []byte("revived"), Stamp: hlc.Stamp{Wall: epoch.UnixMilli() - 1000, Node: testNode}}
	if !Wins(sticky, later) || Wins(later, sticky) {
		t.Fatal("Wins must prefer the sticky record")
	}
	for name, order := range map[string][]Record{"sticky first": {sticky, later}, "sticky last": {later, sticky}} {
		s, _ := mergeStore(t, order)
		got, ok, err := s.Get(k)
		if err != nil || !ok || string(got.Value) != "removed" || !got.Sticky {
			t.Fatalf("%s: Get = %+v, %v, %v", name, got, ok, err)
		}
	}
}

func TestDeletedMarkerBlocksOlderWrite(t *testing.T) {
	k := Key{KindSetting, "x"}
	marker := Record{Key: k, Deleted: true, Stamp: hlc.Stamp{Wall: epoch.UnixMilli() - 1000, Node: testNode}}
	older := Record{Key: k, Value: []byte("live"), Stamp: hlc.Stamp{Wall: epoch.UnixMilli() - 2000, Node: testNode}}
	s, _ := mergeStore(t, []Record{marker, older})
	if _, ok, err := s.Get(k); ok || err != nil {
		t.Fatalf("Get = %v, %v; want not found", ok, err)
	}
	if got := state(t, s); !reflect.DeepEqual(got, []Record{marker}) {
		t.Fatalf("state = %+v; want only the marker", got)
	}
}
