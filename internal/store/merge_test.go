package store

import (
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"testing"
	"testing/quick"
	"time"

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

func applyAll(t *testing.T, s *Store, c *hlc.Clock, records []Record) {
	t.Helper()
	for _, r := range records {
		if _, err := s.Apply(c, r); err != nil {
			t.Fatalf("Apply %+v: %v", r, err)
		}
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

func sortedDigest(t *testing.T, s *Store) []DigestEntry {
	t.Helper()
	d, err := s.Digest()
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(d, func(a, b DigestEntry) int {
		if a.Key.Kind != b.Key.Kind {
			return compareStrings(string(a.Key.Kind), string(b.Key.Kind))
		}
		return compareStrings(a.Key.ID, b.Key.ID)
	})
	return d
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func TestMergeCommutative(t *testing.T) {
	prop := func(seed int64) bool {
		rng := rand.New(rand.NewSource(seed))
		records := genRecords(rng, 20)
		shuffled := slices.Clone(records)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		a, _ := mergeStore(t, records)
		b, _ := mergeStore(t, shuffled)
		return reflect.DeepEqual(sortedDigest(t, a), sortedDigest(t, b))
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
		return reflect.DeepEqual(sortedDigest(t, once), sortedDigest(t, twice))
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

		return reflect.DeepEqual(sortedDigest(t, left), sortedDigest(t, right))
	}
	if err := quick.Check(prop, &quick.Config{MaxCount: 50}); err != nil {
		t.Fatal(err)
	}
}

func TestStickyBeatsLaterStamp(t *testing.T) {
	k := Key{KindNode, "n"}
	sticky := Record{Key: k, Value: []byte("removed"), Sticky: true, Stamp: hlc.Stamp{Wall: epoch.UnixMilli() - 3600_000, Node: testNode}}
	later := Record{Key: k, Value: []byte("revived"), Stamp: hlc.Stamp{Wall: epoch.UnixMilli() - 1000, Node: testNode}}
	if later.Stamp.Wall-sticky.Stamp.Wall < int64(time.Hour/time.Millisecond)-2000 {
		t.Fatal("test setup: non-sticky record must be about an hour later")
	}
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
	digest := sortedDigest(t, s)
	if len(digest) != 1 || digest[0].Key != k || digest[0].Stamp != marker.Stamp {
		t.Fatalf("Digest = %+v; want the marker", digest)
	}
}
