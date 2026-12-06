package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/hlc"
)

// A store with no merge mark has the zero stamp. AdvanceMergeMark only moves
// it up, writes nothing when it would not move, and the mark is kept across
// a reopen.
func TestMergeMarkAdvancesAndIsKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	s := openStore(t, path)
	if got, err := s.MergeMark(); err != nil || got != (hlc.Stamp{}) {
		t.Fatalf("MergeMark of a new store = %+v, %v; want the zero stamp", got, err)
	}
	c := newClock(clock.NewFake(epoch))
	early := mustPut(t, s, c, Key{KindSetting, "a"}, "1", false).Stamp
	late := mustPut(t, s, c, Key{KindSetting, "b"}, "2", false).Stamp

	if err := s.AdvanceMergeMark(late); err != nil {
		t.Fatal(err)
	}
	before := committedWrites(t, s)
	if err := s.AdvanceMergeMark(early); err != nil {
		t.Fatal(err)
	}
	if got := committedWrites(t, s) - before; got != 0 {
		t.Fatalf("AdvanceMergeMark to an earlier stamp committed %d write transactions, want none", got)
	}
	if got, err := s.MergeMark(); err != nil || got != late {
		t.Fatalf("MergeMark after advancing to %+v, then to the earlier %+v = %+v, %v; want %+v", late, early, got, err, late)
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, path)
	if got, err := s.MergeMark(); err != nil || got != late {
		t.Fatalf("MergeMark after a reopen = %+v, %v; want %+v", got, err, late)
	}
}

// The merge mark is the store's own: it is in no digest, so it is never
// replicated or merged.
func TestMergeMarkIsNoRecord(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	if err := s.AdvanceMergeMark(c.Now()); err != nil {
		t.Fatal(err)
	}
	if digest, err := s.Digest(); err != nil || len(digest) != 0 {
		t.Fatalf("Digest of a store with a merge mark and no record = %+v, %v; want empty", digest, err)
	}
	if recs, err := s.NewerThan(nil); err != nil || len(recs) != 0 {
		t.Fatalf("NewerThan(nil) of a store with a merge mark and no record = %+v, %v; want none", recs, err)
	}
}

// Replace sets the merge mark to the latest stamp of its clock, which has
// observed the records given: a peer holds every one of them. The mark may
// go down, from a mark of a clock that was ahead.
func TestReplaceSetsTheMergeMark(t *testing.T) {
	s := newStore(t)
	ahead := hlc.Stamp{Wall: epoch.Add(24 * time.Hour).UnixMilli(), Node: testNode}
	if err := s.AdvanceMergeMark(ahead); err != nil {
		t.Fatal(err)
	}
	c := newClock(clock.NewFake(epoch))
	if err := s.Replace(c, []Record{setting("a", "1", -2*time.Second), setting("b", "2", -time.Second)}); err != nil {
		t.Fatal(err)
	}
	got, err := s.MergeMark()
	if err != nil || got != c.Latest() {
		t.Fatalf("MergeMark after Replace = %+v, %v; want the clock's latest, %+v", got, err, c.Latest())
	}
	if want := setting("b", "2", -time.Second).Stamp; got != want {
		t.Fatalf("MergeMark after Replace = %+v, want the latest stamp replaced in, %+v", got, want)
	}
}
