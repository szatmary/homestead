package store

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.etcd.io/bbolt"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/hlc"
)

var epoch = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

var testNode = uuid.MustParse("00000000-0000-0000-0000-000000000001")

func newClock(fake *clock.Fake) *hlc.Clock {
	return hlc.New(testNode, fake, hlc.Stamp{})
}

func openStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// fsync per transaction dominates test time; durability is not under test.
	s.db.NoSync = true
	t.Cleanup(func() { s.Close() })
	return s
}

func newStore(t *testing.T) *Store {
	t.Helper()
	return openStore(t, filepath.Join(t.TempDir(), "store.db"))
}

func mustPut(t *testing.T, s *Store, c *hlc.Clock, k Key, v string, sticky bool) Record {
	t.Helper()
	r, err := s.Put(c, k, []byte(v), sticky)
	if err != nil {
		t.Fatalf("Put %v: %v", k, err)
	}
	return r
}

func TestPutGetList(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))

	a := Key{KindSetting, "a"}
	b := Key{KindSetting, "b"}
	other := Key{KindToken, "t"}
	mustPut(t, s, c, a, "one", false)
	mustPut(t, s, c, b, "two", false)
	mustPut(t, s, c, other, "tok", false)

	got, ok, err := s.Get(a)
	if err != nil || !ok || string(got.Value) != "one" || got.Key != a {
		t.Fatalf("Get(a) = %+v, %v, %v", got, ok, err)
	}
	if _, ok, err := s.Get(Key{KindSetting, "missing"}); err != nil || ok {
		t.Fatalf("Get(missing) = %v, %v", ok, err)
	}

	list, err := s.List(KindSetting)
	if err != nil || len(list) != 2 {
		t.Fatalf("List = %+v, %v", list, err)
	}

	if _, err := s.Delete(c, a); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok, _ := s.Get(a); ok {
		t.Fatal("deleted record still returned by Get")
	}
	list, _ = s.List(KindSetting)
	if len(list) != 1 || list[0].Key != b {
		t.Fatalf("List after delete = %+v", list)
	}
}

// Lookup, unlike Get, finds a deletion marker: it tells a record that was
// deleted from one that never was.
func TestLookupFindsDeletionMarkers(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	live, deleted := Key{KindSetting, "live"}, Key{KindSetting, "deleted"}
	stored := mustPut(t, s, c, live, "one", false)
	mustPut(t, s, c, deleted, "two", false)
	marker, err := s.Delete(c, deleted)
	if err != nil {
		t.Fatal(err)
	}

	if got, ok, err := s.Lookup(live); err != nil || !ok || !reflect.DeepEqual(got, stored) {
		t.Errorf("Lookup(live) = %+v, %v, %v; want %+v", got, ok, err, stored)
	}
	if got, ok, err := s.Lookup(deleted); err != nil || !ok || !reflect.DeepEqual(got, marker) || !got.Deleted {
		t.Errorf("Lookup(deleted) = %+v, %v, %v; want the deletion marker %+v", got, ok, err, marker)
	}
	if got, ok, err := s.Lookup(Key{KindSetting, "never"}); err != nil || ok {
		t.Errorf("Lookup(never written) = %+v, %v, %v; want nothing", got, ok, err)
	}
}

func TestPutUnknownKind(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	if _, err := s.Put(c, Key{Kind("bogus"), "x"}, nil, false); err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("Put with unknown kind: %v", err)
	}
}

func TestPutAgainstStickyRecordIsSuperseded(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	k := Key{KindNode, "n"}
	mustPut(t, s, c, k, "removed", true)
	if _, err := s.Put(c, k, []byte("back"), false); !errors.Is(err, ErrSuperseded) {
		t.Fatalf("Put over sticky record: %v", err)
	}
	got, _, _ := s.Get(k)
	if string(got.Value) != "removed" {
		t.Fatalf("sticky record changed: %q", got.Value)
	}
}

// stampAt returns testNode's stamp at offset from epoch.
func stampAt(offset time.Duration) hlc.Stamp {
	return hlc.Stamp{Wall: epoch.Add(offset).UnixMilli(), Node: testNode}
}

// setting returns a setting record with id and value, stamped at offset.
func setting(id, value string, offset time.Duration) Record {
	return Record{Key: Key{KindSetting, id}, Value: []byte(value), Stamp: stampAt(offset)}
}

func mustApplyBatch(t *testing.T, s *Store, c *hlc.Clock, recs ...Record) {
	t.Helper()
	if err := s.ApplyBatch(c, recs); err != nil {
		t.Fatalf("ApplyBatch: %v", err)
	}
}

// receive returns the next record ch delivers.
func receive(t *testing.T, ch <-chan Record) Record {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("gave up waiting for a record from the subscription")
		panic("unreachable")
	}
}

func TestApplyBatchRefusesFutureStamp(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	before := c.Latest()

	err := s.ApplyBatch(c, []Record{setting("valid", "v", -time.Second), setting("future", "f", 11*time.Minute)})
	if !errors.Is(err, hlc.ErrFuture) || !strings.Contains(err.Error(), "setting/future") {
		t.Fatalf("ApplyBatch = %v; want an error wrapping hlc.ErrFuture naming setting/future", err)
	}
	if digest, err := s.Digest(); err != nil || len(digest) != 0 {
		t.Fatalf("Digest = %+v, %v; want empty: a refused batch writes nothing", digest, err)
	}
	if got := c.Latest(); got != before {
		t.Fatalf("Latest = %+v, want %+v: a refused batch leaves the clock alone", got, before)
	}
}

// WriteBatch stores this node's own records, values and deletion markers,
// each with a fresh stamp, in one transaction, and announces them in order.
func TestWriteBatch(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	gone := mustPut(t, s, c, Key{KindSecret, "gone"}, "old", false)
	ch, cancel := s.Subscribe()
	defer cancel()
	before := committedWrites(t, s)

	stored, err := s.WriteBatch(c, []Record{
		{Key: Key{KindSecret, "new"}, Value: []byte("sealed")},
		{Key: Key{KindWorkload, "mediaserver"}, Value: []byte("file")},
		{Key: gone.Key, Deleted: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := committedWrites(t, s) - before; got != 1 {
		t.Errorf("WriteBatch committed %d write transactions, want 1", got)
	}
	if len(stored) != 3 || stored[0].Stamp.Compare(gone.Stamp) <= 0 || stored[1].Stamp.Compare(stored[0].Stamp) <= 0 || stored[2].Stamp.Compare(stored[1].Stamp) <= 0 {
		t.Fatalf("WriteBatch = %+v, want the three records with fresh stamps, in order", stored)
	}
	for i, want := range stored {
		if got, ok, err := s.Lookup(want.Key); err != nil || !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("Lookup(%v) = %+v, %v, %v; want %+v", want.Key, got, ok, err, want)
		}
		if got := receive(t, ch); !reflect.DeepEqual(got, want) {
			t.Errorf("announcement %d = %+v, want %+v", i, got, want)
		}
	}
}

// A batch one of whose records loses to the record at its key, as to a
// sticky one, stores none of them, and announces nothing.
func TestWriteBatchIsAllOrNothing(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	sticky := mustPut(t, s, c, Key{KindNode, "n"}, "removed", true)
	ch, cancel := s.Subscribe()
	defer cancel()

	_, err := s.WriteBatch(c, []Record{
		{Key: Key{KindSecret, "s"}, Value: []byte("sealed")},
		{Key: sticky.Key, Value: []byte("back")},
	})
	if !errors.Is(err, ErrSuperseded) {
		t.Fatalf("WriteBatch over a sticky record = %v, want ErrSuperseded", err)
	}
	if got := state(t, s); !reflect.DeepEqual(got, []Record{sticky}) {
		t.Errorf("state = %+v, want only the sticky record", got)
	}
	sentinel := mustPut(t, s, c, Key{KindSetting, "sentinel"}, "s", false)
	if got := receive(t, ch); !reflect.DeepEqual(got, sentinel) {
		t.Errorf("first announcement = %+v, want the sentinel: a record of the refused batch was announced", got)
	}
}

// Amend replaces the record it was made from, and loses to any other change of
// that record: one the store holds already, and one that a merge brings later.
func TestAmendLosesToAnyOtherChange(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	base, change := setting("x", "base", -3*time.Second), setting("x", "changed elsewhere", -2*time.Second)
	mustApplyBatch(t, s, c, base)

	amended, err := s.Amend(c, base.Stamp, Record{Key: base.Key, Value: []byte("amended")})
	if err != nil {
		t.Fatal(err)
	}
	if got := state(t, s); !reflect.DeepEqual(got, []Record{amended}) || string(amended.Value) != "amended" {
		t.Fatalf("state = %+v, want the amended record %+v", got, amended)
	}
	mustApplyBatch(t, s, c, change)
	if got := state(t, s); !reflect.DeepEqual(got, []Record{change}) {
		t.Fatalf("state = %+v, want the change that a merge brought, %+v", got, change)
	}
	if _, err := s.Amend(c, base.Stamp, Record{Key: base.Key, Value: []byte("amended again")}); !errors.Is(err, ErrSuperseded) {
		t.Errorf("Amend of a record changed since = %v, want ErrSuperseded", err)
	}
	if got := state(t, s); !reflect.DeepEqual(got, []Record{change}) {
		t.Errorf("state = %+v, want the change still, %+v", got, change)
	}
}

func TestApplyBatchStoresAndAnnouncesOnlyWinners(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	held := setting("x", "held", -3*time.Second)
	mustApplyBatch(t, s, c, held)
	ch, cancel := s.Subscribe()
	defer cancel()

	older := setting("x", "older", -4*time.Second)
	fresh := setting("fresh", "fresh", -2*time.Second)
	newer := setting("x", "newer", -time.Second)
	// older loses to held, and held does not replace itself; newer wins, and
	// then older loses again, to newer, within the same batch.
	mustApplyBatch(t, s, c, older, held, fresh, newer, older)

	if got := state(t, s); !reflect.DeepEqual(got, []Record{fresh, newer}) {
		t.Fatalf("state = %+v, want only the winners %+v", got, []Record{fresh, newer})
	}
	sentinel := mustPut(t, s, c, Key{KindSetting, "sentinel"}, "s", false)
	for i, want := range []Record{fresh, newer, sentinel} {
		if got := receive(t, ch); !reflect.DeepEqual(got, want) {
			t.Fatalf("announcement %d = %+v, want %+v", i, got, want)
		}
	}
}

func TestApplyBatchIsOneTransaction(t *testing.T) {
	s := newStore(t)
	before := committedWrites(t, s)

	mustApplyBatch(t, s, newClock(clock.NewFake(epoch)),
		setting("a", "1", -3*time.Second),
		Record{Key: Key{KindToken, "t"}, Value: []byte("2"), Stamp: stampAt(-2 * time.Second)},
		Record{Key: Key{KindSecret, "s"}, Deleted: true, Stamp: stampAt(-time.Second)},
	)

	if got := committedWrites(t, s) - before; got != 1 {
		t.Fatalf("ApplyBatch committed %d write transactions, want 1", got)
	}
}

func TestApplyBatchAnnouncesOnlyAfterCommit(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	ch, cancel := s.Subscribe()
	defer cancel()

	// bbolt refuses the second record's empty id after the first record is
	// put in the same transaction, so the transaction fails: nothing is
	// stored, and nothing may be announced.
	first := setting("first", "1", -2*time.Second)
	if err := s.ApplyBatch(c, []Record{first, setting("", "2", -time.Second)}); err == nil {
		t.Fatal("ApplyBatch of a record with an empty id succeeded")
	}
	if got := state(t, s); len(got) != 0 {
		t.Fatalf("state = %+v after a failed transaction, want empty", got)
	}
	sentinel := mustPut(t, s, c, Key{KindSetting, "sentinel"}, "s", false)
	if got := receive(t, ch); !reflect.DeepEqual(got, sentinel) {
		t.Fatalf("first announcement = %+v, want the sentinel %+v: a record of a failed transaction was announced", got, sentinel)
	}

	// When the transaction commits, a subscriber that hears of the batch's
	// first record already finds every record of it stored.
	batch := []Record{setting("a", "1", -3*time.Second), setting("b", "2", -2*time.Second), setting("c", "3", -time.Second)}
	mustApplyBatch(t, s, c, batch...)
	if got := receive(t, ch); !reflect.DeepEqual(got, batch[0]) {
		t.Fatalf("announcement = %+v, want %+v", got, batch[0])
	}
	for _, r := range batch {
		if got, ok, err := s.Get(r.Key); err != nil || !ok || !reflect.DeepEqual(got, r) {
			t.Fatalf("Get(%v) = %+v, %v, %v when the batch's first record was announced", r.Key, got, ok, err)
		}
	}
}

func TestNewerThan(t *testing.T) {
	local := newStore(t)
	c := newClock(clock.NewFake(epoch))
	at := func(offset int64) hlc.Stamp {
		return hlc.Stamp{Wall: epoch.UnixMilli() + offset, Node: testNode}
	}
	apply := func(k Key, offset int64, sticky bool) {
		t.Helper()
		mustApplyBatch(t, local, c, Record{Key: k, Value: []byte("v"), Stamp: at(offset), Sticky: sticky})
	}
	same := Key{KindSetting, "same"}
	ours := Key{KindSetting, "ours-newer"}
	theirs := Key{KindSetting, "theirs-newer"}
	lacks := Key{KindToken, "remote-lacks"}
	sticky := Key{KindNode, "ours-sticky"}
	apply(same, -10, false)
	apply(ours, -5, false)
	apply(theirs, -20, false)
	apply(lacks, -7, false)
	apply(sticky, -30, true)

	remote := []DigestEntry{
		{Key: same, Stamp: at(-10)},
		{Key: ours, Stamp: at(-9)},
		{Key: theirs, Stamp: at(-1)},
		{Key: sticky, Stamp: at(-1)},
		{Key: Key{KindSetting, "only-remote"}, Stamp: at(-1)},
	}
	got, err := local.NewerThan(remote)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[Key]bool{}
	for _, r := range got {
		keys[r.Key] = true
	}
	want := map[Key]bool{ours: true, lacks: true, sticky: true}
	if len(keys) != len(want) || len(got) != len(want) {
		t.Fatalf("NewerThan keys = %v, want %v", keys, want)
	}
	for k := range want {
		if !keys[k] {
			t.Fatalf("NewerThan missing %v; got %v", k, keys)
		}
	}
}

func TestSubscribeSeesPutApplyBatchAndDelete(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	ch, cancel := s.Subscribe()
	defer cancel()

	put := mustPut(t, s, c, Key{KindSetting, "p"}, "put", false)
	applied := Record{Key: Key{KindSetting, "a"}, Value: []byte("applied"), Stamp: hlc.Stamp{Wall: epoch.UnixMilli() - 1000, Node: testNode}}
	mustApplyBatch(t, s, c, applied)
	// A record that loses must not be announced.
	mustApplyBatch(t, s, c, Record{Key: applied.Key, Stamp: hlc.Stamp{Wall: epoch.UnixMilli() - 2000, Node: testNode}})
	del, err := s.Delete(c, put.Key)
	if err != nil {
		t.Fatal(err)
	}

	for i, want := range []Record{put, applied, del} {
		got := <-ch
		if got.Key != want.Key || got.Stamp != want.Stamp || got.Deleted != want.Deleted || !bytes.Equal(got.Value, want.Value) {
			t.Fatalf("event %d = %+v, want %+v", i, got, want)
		}
	}
}

func TestSubscribeCancelClosesChannel(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	ch, cancel := s.Subscribe()
	cancel()
	cancel() // idempotent
	mustPut(t, s, c, Key{KindSetting, "x"}, "v", false)
	if _, open := <-ch; open {
		t.Fatal("channel delivered an event after cancel")
	}
}

func TestSlowSubscriberDoesNotBlockWrites(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	ch, cancel := s.Subscribe()
	defer cancel()
	const n = 200
	for range n {
		mustPut(t, s, c, Key{KindSetting, "k"}, "v", false)
	}
	for range n {
		<-ch
	}
}

func TestReopenKeepsRecordsAndLatest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	c := newClock(clock.NewFake(epoch))
	mustPut(t, s, c, Key{KindSetting, "a"}, "1", false)
	last := mustPut(t, s, c, Key{KindSecret, "b"}, "2", true)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s = openStore(t, path)
	got, ok, err := s.Get(Key{KindSecret, "b"})
	if err != nil || !ok || !got.Sticky || got.Stamp != last.Stamp || string(got.Value) != "2" {
		t.Fatalf("Get after reopen = %+v, %v, %v", got, ok, err)
	}
	latest, err := s.Latest()
	if err != nil || latest != last.Stamp {
		t.Fatalf("Latest = %+v, %v; want %+v", latest, err, last.Stamp)
	}
}

func TestLatestOfEmptyStoreIsZero(t *testing.T) {
	latest, err := newStore(t).Latest()
	if err != nil || !latest.IsZero() {
		t.Fatalf("Latest = %+v, %v", latest, err)
	}
}

// Replace leaves the store holding the records it is given, and only those:
// what it held before, markers included, is gone, though its stamps were
// later; of two given records at one key the winner is kept. It announces
// what it stored, and the store takes writes after it.
func TestReplace(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	mustPut(t, s, c, Key{KindSetting, "a"}, "held", false)
	if _, err := s.Delete(c, Key{KindToken, "gone"}); err != nil {
		t.Fatal(err)
	}
	ch, cancel := s.Subscribe()
	defer cancel()

	older := setting("a", "older", -2*time.Second)
	newer := setting("a", "newer", -time.Second)
	other := setting("b", "other", -3*time.Second)
	if err := s.Replace(c, []Record{newer, other, older}); err != nil {
		t.Fatal(err)
	}

	if got := state(t, s); !reflect.DeepEqual(got, []Record{newer, other}) {
		t.Fatalf("state = %+v, want only the records given, winners at each key, %+v", got, []Record{newer, other})
	}
	for i, want := range []Record{newer, other} {
		if got := receive(t, ch); !reflect.DeepEqual(got, want) {
			t.Fatalf("announcement %d = %+v, want %+v", i, got, want)
		}
	}
	mustPut(t, s, c, Key{KindSetting, "c"}, "after", false)
	if got, ok, _ := s.Get(Key{KindSetting, "c"}); !ok || string(got.Value) != "after" {
		t.Fatalf("store unusable after Replace: %+v %v", got, ok)
	}
}

// Replace with no records empties the store.
func TestReplaceWithNothingEmptiesTheStore(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	mustPut(t, s, c, Key{KindSetting, "a"}, "1", false)
	if err := s.Replace(c, nil); err != nil {
		t.Fatal(err)
	}
	if digest, err := s.Digest(); err != nil || len(digest) != 0 {
		t.Fatalf("Digest after Replace with nothing = %+v, %v; want empty", digest, err)
	}
}

// Replace refuses a batch that ApplyBatch would refuse before changing
// anything: the store keeps what it held, and the clock is left alone.
func TestReplaceRefusesAFutureStampAndChangesNothing(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	held := mustPut(t, s, c, Key{KindSetting, "a"}, "held", false)
	before := c.Latest()

	err := s.Replace(c, []Record{setting("future", "f", 11*time.Minute)})
	if !errors.Is(err, hlc.ErrFuture) {
		t.Fatalf("Replace = %v; want an error wrapping hlc.ErrFuture", err)
	}
	if got := state(t, s); !reflect.DeepEqual(got, []Record{held}) {
		t.Fatalf("state = %+v, want what the store held, %+v", got, []Record{held})
	}
	if got := c.Latest(); got != before {
		t.Fatalf("Latest = %+v, want %+v: a refused batch leaves the clock alone", got, before)
	}
}

// committedWrites returns the ID of the newest committed write transaction.
func committedWrites(t *testing.T, s *Store) int {
	t.Helper()
	tx, err := s.db.Begin(false)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	return tx.ID()
}

func TestReplaceIsOneTransaction(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	mustPut(t, s, c, Key{KindSetting, "a"}, "1", false)
	before := committedWrites(t, s)

	if err := s.Replace(c, []Record{setting("b", "2", -time.Second), setting("c", "3", -time.Second)}); err != nil {
		t.Fatal(err)
	}

	if got := committedWrites(t, s) - before; got != 1 {
		t.Fatalf("Replace committed %d write transactions, want 1", got)
	}
}

func TestApplyBatchUnknownKindLeavesClockAndStoreAlone(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	before := c.Latest()
	bogus := Record{Key: Key{Kind("bogus"), "x"}, Value: []byte("v"), Stamp: hlc.Stamp{Wall: epoch.Add(time.Minute).UnixMilli(), Node: testNode}}

	if err := s.ApplyBatch(c, []Record{setting("valid", "v", -time.Second), bogus}); err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("ApplyBatch with unknown kind: %v; want an error naming the kind", err)
	}
	if got := c.Latest(); got != before {
		t.Fatalf("clock advanced to %+v by a batch with a record of unknown kind", got)
	}
	if got := state(t, s); len(got) != 0 {
		t.Fatalf("state = %+v, want empty: the batch is refused whole", got)
	}
}

func TestClosedStoreReturnsErrClosed(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	k := Key{KindSetting, "a"}
	mustPut(t, s, c, k, "1", false)
	s.SetSealer(&fakeSealer{}) // so that SealInPlace reaches the file
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	for name, call := range map[string]func() error{
		"Get":           func() error { _, _, err := s.Get(k); return err },
		"Lookup":        func() error { _, _, err := s.Lookup(k); return err },
		"List":          func() error { _, err := s.List(KindSetting); return err },
		"Digest":        func() error { _, err := s.Digest(); return err },
		"Latest":        func() error { _, err := s.Latest(); return err },
		"NewerThan":     func() error { _, err := s.NewerThan(nil); return err },
		"Put":           func() error { _, err := s.Put(c, k, []byte("2"), false); return err },
		"Delete":        func() error { _, err := s.Delete(c, k); return err },
		"ApplyBatch":    func() error { return s.ApplyBatch(c, []Record{setting("b", "1", -time.Second)}) },
		"Replace":       func() error { return s.Replace(c, []Record{setting("b", "1", -time.Second)}) },
		"SealInPlace":   func() error { _, err := s.SealInPlace(); return err },
		"CompactionDue": func() error { _, err := s.CompactionDue(); return err },
	} {
		if err := call(); !errors.Is(err, ErrClosed) {
			t.Errorf("%s on a closed store = %v, want ErrClosed", name, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Errorf("Close on a closed store = %v, want nil: it does nothing", err)
	}
}

func TestSubscribeAfterClose(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	ch, cancel := s.Subscribe()

	select {
	case _, open := <-ch:
		if open {
			t.Fatal("channel from a closed store delivered a record")
		}
	default:
		t.Fatal("channel from a closed store is not closed")
	}
	if n := len(s.subs.subs); n != 0 {
		t.Fatalf("closed store registered %d subscriptions", n)
	}
	cancel()
	cancel()
}

func TestOpenLockedFileTimesOut(t *testing.T) {
	t.Parallel() // waits out openTimeout on the real clock
	path := filepath.Join(t.TempDir(), "store.db")
	openStore(t, path)

	start := time.Now()
	_, err := Open(path)
	elapsed := time.Since(start)

	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("Open of a locked store: %v; want an error naming %s", err, path)
	}
	if limit := openTimeout + time.Second; elapsed > limit {
		t.Fatalf("Open of a locked store took %v, want at most %v", elapsed, limit)
	}
}

func TestShortRecordIsErrorNamingKey(t *testing.T) {
	s := newStore(t)
	k := Key{KindSetting, "short"}
	err := s.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(k.Kind)).Put([]byte(k.ID), make([]byte, headerSize-1))
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := s.Get(k); err == nil || !strings.Contains(err.Error(), "setting/short") {
		t.Fatalf("Get of a short record: %v; want an error naming setting/short", err)
	}
}

// A header with a flag bit this version does not know is refused, naming the
// record and its flags, rather than read as if the bit were clear: that is
// how a build older than flagSealed would misread a sealed value.
func TestUnknownFlagIsErrorNamingKey(t *testing.T) {
	s := newStore(t)
	k := Key{KindSetting, "odd"}
	raw := make([]byte, headerSize)
	putStamp(raw, stampAt(-time.Second))
	raw[stampSize] = flagSticky | 1<<5
	err := s.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(k.Kind)).Put([]byte(k.ID), raw)
	})
	if err != nil {
		t.Fatal(err)
	}

	for name, call := range map[string]func() error{
		"Get":    func() error { _, _, err := s.Get(k); return err },
		"Digest": func() error { _, err := s.Digest(); return err },
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "setting/odd") || !strings.Contains(err.Error(), "00100010") {
			t.Errorf("%s of a record with an unknown flag: %v; want an error naming setting/odd and its flags 00100010", name, err)
		}
	}
}

func TestOpenCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "corrupt.db")
	junk := make([]byte, 100)
	for i := range junk {
		junk[i] = byte(i*37 + 11)
	}
	if err := os.WriteFile(path, junk, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("Open corrupt file: %v; want error naming %s", err, path)
	}
}

// A store file cut short, with its header intact, refuses to open, naming
// the file, where bbolt alone would read past its end and crash the process.
func TestOpenTruncatedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "truncated.db")
	s := openStore(t, path)
	c := newClock(clock.NewFake(epoch))
	value := strings.Repeat("v", 1024)
	for i := range 200 {
		mustPut(t, s, c, Key{KindSetting, fmt.Sprintf("s%03d", i)}, value, false)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, info.Size()/2); err != nil {
		t.Fatal(err)
	}

	_, err = Open(path)
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("Open truncated file: %v; want an error naming %s as truncated", err, path)
	}
}
