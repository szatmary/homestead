package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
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

func TestApplyRefusesFutureStamp(t *testing.T) {
	s := newStore(t)
	fake := clock.NewFake(epoch)
	c := newClock(fake)
	k := Key{KindSetting, "x"}
	future := Record{Key: k, Value: []byte("v"), Stamp: hlc.Stamp{Wall: epoch.Add(11 * time.Minute).UnixMilli(), Node: testNode}}
	applied, err := s.Apply(c, future)
	if !errors.Is(err, hlc.ErrFuture) || applied {
		t.Fatalf("Apply = %v, %v; want ErrFuture", applied, err)
	}
	digest, err := s.Digest()
	if err != nil || len(digest) != 0 {
		t.Fatalf("Digest = %+v, %v; want empty", digest, err)
	}
}

func TestApplyReportsWhetherApplied(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	k := Key{KindSetting, "x"}
	newer := Record{Key: k, Value: []byte("new"), Stamp: hlc.Stamp{Wall: epoch.UnixMilli() - 1000, Node: testNode}}
	older := Record{Key: k, Value: []byte("old"), Stamp: hlc.Stamp{Wall: epoch.UnixMilli() - 2000, Node: testNode}}
	if ok, err := s.Apply(c, newer); !ok || err != nil {
		t.Fatalf("Apply newer = %v, %v", ok, err)
	}
	if ok, err := s.Apply(c, older); ok || err != nil {
		t.Fatalf("Apply older = %v, %v", ok, err)
	}
	if ok, err := s.Apply(c, newer); ok || err != nil {
		t.Fatalf("Apply same stamp again = %v, %v", ok, err)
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
		if _, err := local.Apply(c, Record{Key: k, Value: []byte("v"), Stamp: at(offset), Sticky: sticky}); err != nil {
			t.Fatal(err)
		}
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

func TestSubscribeSeesPutAndApply(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	ch, cancel := s.Subscribe()
	defer cancel()

	put := mustPut(t, s, c, Key{KindSetting, "p"}, "put", false)
	applied := Record{Key: Key{KindSetting, "a"}, Value: []byte("applied"), Stamp: hlc.Stamp{Wall: epoch.UnixMilli() - 1000, Node: testNode}}
	if ok, err := s.Apply(c, applied); !ok || err != nil {
		t.Fatalf("Apply = %v, %v", ok, err)
	}
	// An Apply that loses must not be announced.
	if ok, _ := s.Apply(c, Record{Key: applied.Key, Stamp: hlc.Stamp{Wall: epoch.UnixMilli() - 2000, Node: testNode}}); ok {
		t.Fatal("older record applied")
	}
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

func TestWipe(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	mustPut(t, s, c, Key{KindSetting, "a"}, "1", false)
	if _, err := s.Delete(c, Key{KindToken, "gone"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Wipe(); err != nil {
		t.Fatal(err)
	}
	digest, err := s.Digest()
	if err != nil || len(digest) != 0 {
		t.Fatalf("Digest after Wipe = %+v, %v", digest, err)
	}
	mustPut(t, s, c, Key{KindSetting, "a"}, "2", false)
	if got, ok, _ := s.Get(Key{KindSetting, "a"}); !ok || string(got.Value) != "2" {
		t.Fatalf("store unusable after Wipe: %+v %v", got, ok)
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

func TestWipeIsOneTransaction(t *testing.T) {
	s := newStore(t)
	mustPut(t, s, newClock(clock.NewFake(epoch)), Key{KindSetting, "a"}, "1", false)
	before := committedWrites(t, s)

	if err := s.Wipe(); err != nil {
		t.Fatal(err)
	}

	if got := committedWrites(t, s) - before; got != 1 {
		t.Fatalf("Wipe committed %d write transactions, want 1", got)
	}
}

func TestApplyUnknownKindLeavesClockAlone(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	before := c.Latest()
	bogus := Record{Key: Key{Kind("bogus"), "x"}, Value: []byte("v"), Stamp: hlc.Stamp{Wall: epoch.Add(time.Minute).UnixMilli(), Node: testNode}}

	if _, err := s.Apply(c, bogus); err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("Apply with unknown kind: %v; want an error naming the kind", err)
	}
	if got := c.Latest(); got != before {
		t.Fatalf("clock advanced to %+v by a record of unknown kind", got)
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
