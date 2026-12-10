package store

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.etcd.io/bbolt"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/hlc"
)

// fakeSealer seals a value by putting its key in front of it and flipping
// every bit of it, so a sealed value holds none of its plain bytes, and Open
// refuses a value sealed under another key. It seals every kind but
// KindNode, and counts its calls. Open fails with openErr if it is set.
type fakeSealer struct {
	openErr error
	seals   atomic.Int64
	opens   atomic.Int64
}

func (f *fakeSealer) Sealable(k Key) bool { return k.Kind != KindNode }

func (f *fakeSealer) Seal(k Key, plain []byte) ([]byte, error) {
	f.seals.Add(1)
	return append(fakeSealPrefix(k), flipped(plain)...), nil
}

func (f *fakeSealer) Open(k Key, sealed []byte) ([]byte, error) {
	f.opens.Add(1)
	if f.openErr != nil {
		return nil, f.openErr
	}
	rest, ok := bytes.CutPrefix(sealed, fakeSealPrefix(k))
	if !ok {
		return nil, fmt.Errorf("fake sealer: the value is not sealed under %s/%s", k.Kind, k.ID)
	}
	return flipped(rest), nil
}

// fakeSealPrefix is what fakeSealer puts in front of a value it seals at k.
func fakeSealPrefix(k Key) []byte { return []byte("sealed " + string(k.Kind) + "/" + k.ID + ":") }

// flipped returns a copy of b with every bit flipped.
func flipped(b []byte) []byte {
	out := make([]byte, len(b))
	for i, c := range b {
		out[i] = ^c
	}
	return out
}

// newSealingStore returns a new store with a fakeSealer set.
func newSealingStore(t *testing.T) (*Store, *fakeSealer) {
	t.Helper()
	s := newStore(t)
	sl := &fakeSealer{}
	s.SetSealer(sl)
	return s, sl
}

// rawOf returns a copy of the bytes the store keeps for k.
func rawOf(t *testing.T, s *Store, k Key) []byte {
	t.Helper()
	var raw []byte
	err := s.db.View(func(tx *bbolt.Tx) error {
		v := tx.Bucket([]byte(k.Kind)).Get([]byte(k.ID))
		if v == nil {
			return fmt.Errorf("no record at %s/%s", k.Kind, k.ID)
		}
		raw = bytes.Clone(v)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// isSealed reports whether the header of the record at k says its value is
// sealed.
func isSealed(t *testing.T, s *Store, k Key) bool {
	t.Helper()
	return rawOf(t, s, k)[stampSize]&flagSealed != 0
}

// With a sealer set, the store keeps a sealable kind's value sealed, and
// gives it back plain; a kind the sealer does not seal is kept plain.
func TestPutSealsSealableKinds(t *testing.T) {
	s, _ := newSealingStore(t)
	c := newClock(clock.NewFake(epoch))
	if !s.Sealing() {
		t.Fatal("Sealing() = false with a sealer set")
	}

	w := Key{KindWorkload, "web"}
	put := mustPut(t, s, c, w, "workload-plaintext", false)
	if raw := rawOf(t, s, w); raw[stampSize]&flagSealed == 0 || bytes.Contains(raw, []byte("workload-plaintext")) {
		t.Fatalf("stored workload = %q; want it sealed, with no plaintext", raw)
	}
	if got, ok, err := s.Get(w); err != nil || !ok || !reflect.DeepEqual(got, put) {
		t.Fatalf("Get(%v) = %+v, %v, %v; want the plain record %+v", w, got, ok, err, put)
	}

	n := Key{KindNode, "n"}
	node := mustPut(t, s, c, n, "node-plaintext", false)
	if raw := rawOf(t, s, n); raw[stampSize]&flagSealed != 0 || !bytes.Contains(raw, []byte("node-plaintext")) {
		t.Fatalf("stored node = %q; want it plain", raw)
	}
	if got, ok, err := s.Get(n); err != nil || !ok || !reflect.DeepEqual(got, node) {
		t.Fatalf("Get(%v) = %+v, %v, %v; want %+v", n, got, ok, err, node)
	}
}

// A deletion marker has no value to seal: it is kept plain, and the sealer
// is not asked to seal anything.
func TestDeletedMarkersStayPlain(t *testing.T) {
	s, sl := newSealingStore(t)
	c := newClock(clock.NewFake(epoch))
	w := Key{KindWorkload, "web"}
	mustPut(t, s, c, w, "v", false)
	seals := sl.seals.Load()

	marker, err := s.Delete(c, w)
	if err != nil {
		t.Fatal(err)
	}
	if got := sl.seals.Load() - seals; got != 0 {
		t.Fatalf("Delete called Seal %d times, want none", got)
	}
	if raw := rawOf(t, s, w); len(raw) != headerSize || raw[stampSize]&flagSealed != 0 || raw[stampSize]&flagDeleted == 0 {
		t.Fatalf("stored marker = %q; want a bare header, deleted and not sealed", raw)
	}
	if got, ok, err := s.Lookup(w); err != nil || !ok || !reflect.DeepEqual(got, marker) {
		t.Fatalf("Lookup(%v) = %+v, %v, %v; want the marker %+v", w, got, ok, err, marker)
	}
}

// A sealed value read with no sealer set is an error naming the record; what
// reads only headers still works.
func TestReadSealedWithoutSealer(t *testing.T) {
	s, _ := newSealingStore(t)
	c := newClock(clock.NewFake(epoch))
	w := Key{KindWorkload, "web"}
	put := mustPut(t, s, c, w, "v", false)
	s.SetSealer(nil)
	if s.Sealing() {
		t.Fatal("Sealing() = true after SetSealer(nil)")
	}

	for name, call := range map[string]func() error{
		"Get":       func() error { _, _, err := s.Get(w); return err },
		"Lookup":    func() error { _, _, err := s.Lookup(w); return err },
		"List":      func() error { _, err := s.List(KindWorkload); return err },
		"NewerThan": func() error { _, err := s.NewerThan(nil); return err },
	} {
		if err := call(); !errors.Is(err, ErrNoSealer) || !strings.Contains(err.Error(), "workload/web") {
			t.Errorf("%s of a sealed record with no sealer = %v; want ErrNoSealer naming workload/web", name, err)
		}
	}
	want := []DigestEntry{{Key: w, Stamp: put.Stamp}}
	if got, err := s.Digest(); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("Digest = %+v, %v; want %+v", got, err, want)
	}
	if got, err := s.Latest(); err != nil || got != put.Stamp {
		t.Errorf("Latest = %+v, %v; want %+v", got, err, put.Stamp)
	}
}

// The sealer's error opening a value is wrapped in one naming the record.
func TestOpenErrorNamesRecord(t *testing.T) {
	s, _ := newSealingStore(t)
	c := newClock(clock.NewFake(epoch))
	w := Key{KindWorkload, "web"}
	mustPut(t, s, c, w, "v", false)
	broken := errors.New("fake sealer: the key is not the one the value was sealed with")
	s.SetSealer(&fakeSealer{openErr: broken})

	if _, _, err := s.Get(w); !errors.Is(err, broken) || !strings.Contains(err.Error(), "workload/web") {
		t.Fatalf("Get with a sealer that cannot open the value = %v; want an error naming workload/web wrapping %v", err, broken)
	}
}

// Which of two records wins is decided by their headers alone, so a record
// is merged over a sealed one, or loses to it, with no sealer set.
func TestWriteOverSealedWithoutSealer(t *testing.T) {
	s, _ := newSealingStore(t)
	c := newClock(clock.NewFake(epoch))
	w := Key{KindWorkload, "web"}
	mustApplyBatch(t, s, c, Record{Key: w, Value: []byte("sealed"), Stamp: stampAt(-2 * time.Second)})
	s.SetSealer(nil)

	mustApplyBatch(t, s, c, Record{Key: w, Value: []byte("older"), Stamp: stampAt(-3 * time.Second)})
	if !isSealed(t, s, w) {
		t.Fatal("an older record replaced the sealed one")
	}
	newer := Record{Key: w, Value: []byte("newer"), Stamp: stampAt(-time.Second)}
	mustApplyBatch(t, s, c, newer)
	if got, ok, err := s.Get(w); err != nil || !ok || !reflect.DeepEqual(got, newer) {
		t.Fatalf("Get(%v) = %+v, %v, %v; want the newer record %+v", w, got, ok, err, newer)
	}
}

// A sealing store sends plain records, so a store with no sealer, as on a
// node of an older version, takes them as they are.
func TestNewerThanSendsPlain(t *testing.T) {
	a, _ := newSealingStore(t)
	ca := newClock(clock.NewFake(epoch))
	mustPut(t, a, ca, Key{KindWorkload, "web"}, "alpha", false)
	mustPut(t, a, ca, Key{KindSetting, "s"}, "beta", true)
	mustPut(t, a, ca, Key{KindNode, "n"}, "node", false)
	mustPut(t, a, ca, Key{KindWorkload, "gone"}, "gamma", false)
	if _, err := a.Delete(ca, Key{KindWorkload, "gone"}); err != nil {
		t.Fatal(err)
	}

	b := newStore(t)
	recs, err := a.NewerThan(nil)
	if err != nil {
		t.Fatal(err)
	}
	mustApplyBatch(t, b, newClock(clock.NewFake(epoch)), recs...)

	if got, want := state(t, b), state(t, a); !reflect.DeepEqual(got, want) {
		t.Fatalf("state of the store with no sealer = %+v, want the sender's %+v", got, want)
	}
	if isSealed(t, b, Key{KindWorkload, "web"}) {
		t.Fatal("the store with no sealer kept a sealed value")
	}
}

// NewerThan opens the value of each record it returns, and of no other: a
// record the remote already holds is not opened.
func TestNewerThanOpensOnlyWhatItSends(t *testing.T) {
	s, sl := newSealingStore(t)
	c := newClock(clock.NewFake(epoch))
	var held []DigestEntry
	for i := range 4 {
		r := mustPut(t, s, c, Key{KindWorkload, fmt.Sprintf("w%d", i)}, "v", false)
		if i%2 == 0 {
			held = append(held, DigestEntry{Key: r.Key, Stamp: r.Stamp})
		}
	}
	opens := sl.opens.Load()

	recs, err := s.NewerThan(held)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 {
		t.Fatalf("NewerThan = %+v; want the 2 records the remote does not hold", recs)
	}
	if got := sl.opens.Load() - opens; got != int64(len(recs)) {
		t.Fatalf("NewerThan opened %d values and returned %d records; want one open per record returned", got, len(recs))
	}
}

// A store with a sealer seals the plain values it takes from a peer before
// it keeps them.
func TestApplyBatchSealsReceivedValues(t *testing.T) {
	s, _ := newSealingStore(t)
	w := Key{KindWorkload, "web"}
	received := Record{Key: w, Value: []byte("received-plaintext"), Stamp: stampAt(-time.Second)}
	mustApplyBatch(t, s, newClock(clock.NewFake(epoch)), received)

	if raw := rawOf(t, s, w); raw[stampSize]&flagSealed == 0 || bytes.Contains(raw, []byte("received-plaintext")) {
		t.Fatalf("stored record = %q; want it sealed, with no plaintext", raw)
	}
	if got, ok, err := s.Get(w); err != nil || !ok || !reflect.DeepEqual(got, received) {
		t.Fatalf("Get(%v) = %+v, %v, %v; want %+v", w, got, ok, err, received)
	}
}

// A subscriber of a sealing store hears of plain records.
func TestSubscribeAnnouncesPlain(t *testing.T) {
	s, _ := newSealingStore(t)
	c := newClock(clock.NewFake(epoch))
	ch, cancel := s.Subscribe()
	defer cancel()

	put := mustPut(t, s, c, Key{KindWorkload, "web"}, "put", false)
	applied := Record{Key: Key{KindSetting, "a"}, Value: []byte("applied"), Stamp: stampAt(-time.Second)}
	mustApplyBatch(t, s, c, applied)

	for i, want := range []Record{put, applied} {
		if got := receive(t, ch); !reflect.DeepEqual(got, want) {
			t.Fatalf("announcement %d = %+v, want the plain record %+v", i, got, want)
		}
	}
}

// Replace with a sealer set keeps sealable values sealed.
func TestReplaceSeals(t *testing.T) {
	s, _ := newSealingStore(t)
	w := Record{Key: Key{KindWorkload, "web"}, Value: []byte("workload"), Stamp: stampAt(-2 * time.Second)}
	n := Record{Key: Key{KindNode, "n"}, Value: []byte("node"), Stamp: stampAt(-time.Second)}
	if err := s.Replace(newClock(clock.NewFake(epoch)), []Record{w, n}); err != nil {
		t.Fatal(err)
	}

	if !isSealed(t, s, w.Key) {
		t.Error("Replace kept the workload's value plain")
	}
	if isSealed(t, s, n.Key) {
		t.Error("Replace sealed the node's value")
	}
	if got := state(t, s); !reflect.DeepEqual(got, []Record{n, w}) {
		t.Errorf("state = %+v, want the plain records %+v", got, []Record{n, w})
	}
}

// SealInPlace seals the live records the sealer seals that are still plain,
// and changes nothing else: every stamp, so the digest, and every value read
// back are as they were, and no subscriber hears of it. Calling it again
// seals nothing.
func TestSealInPlace(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	if _, err := s.SealInPlace(); !errors.Is(err, ErrNoSealer) {
		t.Fatalf("SealInPlace with no sealer = %v; want ErrNoSealer", err)
	}
	workload, set := Key{KindWorkload, "web"}, Key{KindSetting, "s"}
	node, gone := Key{KindNode, "n"}, Key{KindWorkload, "gone"}
	mustPut(t, s, c, workload, "alpha", false)
	mustPut(t, s, c, set, "beta", true)
	mustPut(t, s, c, node, "node", false)
	mustPut(t, s, c, gone, "gamma", false)
	if _, err := s.Delete(c, gone); err != nil {
		t.Fatal(err)
	}
	want := state(t, s)
	digest, err := s.Digest()
	if err != nil {
		t.Fatal(err)
	}
	s.SetSealer(&fakeSealer{})
	ch, cancel := s.Subscribe()
	defer cancel()

	if n, err := s.SealInPlace(); err != nil || n != 2 {
		t.Fatalf("SealInPlace = %d, %v; want 2: the live workload and setting", n, err)
	}
	if got, err := s.Digest(); err != nil || !reflect.DeepEqual(got, digest) {
		t.Errorf("Digest after SealInPlace = %+v, %v; want it unchanged, %+v", got, err, digest)
	}
	if got := state(t, s); !reflect.DeepEqual(got, want) {
		t.Errorf("state after SealInPlace = %+v; want it unchanged, %+v", got, want)
	}
	for k, sealed := range map[Key]bool{workload: true, set: true, node: false, gone: false} {
		if got := isSealed(t, s, k); got != sealed {
			t.Errorf("%v sealed = %v, want %v", k, got, sealed)
		}
	}
	if n, err := s.SealInPlace(); err != nil || n != 0 {
		t.Errorf("SealInPlace again = %d, %v; want 0", n, err)
	}
	sentinel := mustPut(t, s, c, Key{KindSetting, "sentinel"}, "s", false)
	if got := receive(t, ch); !reflect.DeepEqual(got, sentinel) {
		t.Fatalf("first announcement = %+v, want the sentinel %+v: SealInPlace announced a record", got, sentinel)
	}
}

// The first SealInPlace on a store marks compaction even when it seals
// nothing. After that, sealing at least one value in place leaves its plain
// value in the file's free pages, so compaction is due; sealing none changes
// nothing.
func TestSealInPlaceMarksCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	s := openStore(t, path)
	s.SetSealer(&fakeSealer{})
	c := newClock(clock.NewFake(epoch))
	mustPut(t, s, c, Key{KindWorkload, "sealed"}, "v", false)
	if n, err := s.SealInPlace(); err != nil || n != 0 {
		t.Fatalf("the first SealInPlace of a sealed store = %d, %v; want 0", n, err)
	}
	if due, err := s.CompactionDue(); err != nil || !due {
		t.Fatalf("CompactionDue after the first SealInPlace, which sealed nothing = %v, %v; want true", due, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Compact(path, path+".compact"); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, path)
	s.SetSealer(&fakeSealer{})
	if n, err := s.SealInPlace(); err != nil || n != 0 {
		t.Fatalf("SealInPlace of a sealed store = %d, %v; want 0", n, err)
	}
	if due, err := s.CompactionDue(); err != nil || due {
		t.Fatalf("CompactionDue after sealing nothing = %v, %v; want false", due, err)
	}

	s.SetSealer(nil)
	mustPut(t, s, c, Key{KindWorkload, "plain"}, "v", false)
	s.SetSealer(&fakeSealer{})
	if n, err := s.SealInPlace(); err != nil || n != 1 {
		t.Fatalf("SealInPlace = %d, %v; want 1", n, err)
	}
	if due, err := s.CompactionDue(); err != nil || !due {
		t.Fatalf("CompactionDue after sealing one value = %v, %v; want true", due, err)
	}
	if n, err := s.SealInPlace(); err != nil || n != 0 {
		t.Fatalf("SealInPlace again = %d, %v; want 0", n, err)
	}
	if due, err := s.CompactionDue(); err != nil || !due {
		t.Fatalf("CompactionDue after sealing nothing more = %v, %v; want it still true", due, err)
	}
}

// A SealInPlace after the store's first, with nothing to seal, commits no
// write transaction, which would sync the disk: a node calls it as each run
// of its tasks starts, and after each refresh of its keyring, and most calls
// find nothing to seal.
func TestSealInPlaceWithNothingToSealWritesNothing(t *testing.T) {
	s, _ := newSealingStore(t)
	c := newClock(clock.NewFake(epoch))
	mustPut(t, s, c, Key{KindWorkload, "sealed"}, "v", false)
	mustPut(t, s, c, Key{KindNode, "n"}, "node", false) // a kind the sealer does not seal
	mustPut(t, s, c, Key{KindWorkload, "gone"}, "v", false)
	if _, err := s.Delete(c, Key{KindWorkload, "gone"}); err != nil { // a marker, which has no value
		t.Fatal(err)
	}
	if _, err := s.SealInPlace(); err != nil { // the store's first, which marks it sealed
		t.Fatal(err)
	}
	before := committedWrites(t, s)
	if n, err := s.SealInPlace(); err != nil || n != 0 {
		t.Fatalf("SealInPlace of a sealed store = %d, %v; want 0", n, err)
	}
	if got := committedWrites(t, s) - before; got != 0 {
		t.Fatalf("SealInPlace with nothing to seal committed %d write transactions, want none", got)
	}
}

// holdNextTx holds the next transaction of any store to begin, before bbolt
// opens it, until release is called or the test ends. held is closed once the
// transaction is held. Every other transaction goes on meanwhile.
func holdNextTx(t *testing.T) (held <-chan struct{}, release func()) {
	t.Helper()
	reached, released := make(chan struct{}), make(chan struct{})
	var taken atomic.Bool
	beforeTx = func() {
		if taken.CompareAndSwap(false, true) {
			close(reached)
			<-released
		}
	}
	var free sync.Once
	release = func() { free.Do(func() { close(released) }) }
	t.Cleanup(func() {
		release()
		beforeTx = func() {}
	})
	return reached, release
}

// Each transaction that reads or writes values loads the sealer as it
// begins, once bbolt has opened it, not as its call starts: a call that
// waits to begin while a sealer is set, and SealInPlace runs, uses that
// sealer. A write that loaded no sealer before it waited would keep its value
// plain after the SealInPlace that the new sealer set off, and nothing would
// seal it then; a read would find the value SealInPlace sealed, with no
// sealer to open it.
func TestTransactionUsesTheSealerSetAsItBegins(t *testing.T) {
	k, other := Key{KindWorkload, "waits"}, Key{KindWorkload, "other"}
	keepOtherPlain := func(t *testing.T, s *Store, c *hlc.Clock) { mustPut(t, s, c, other, "plain", false) }
	for name, tc := range map[string]struct {
		// before writes, with no sealer set, the one value SealInPlace seals
		// while call waits.
		before func(t *testing.T, s *Store, c *hlc.Clock)
		// call waits to begin its transaction while the sealer is set, and
		// fails if it cannot do what it was asked.
		call func(s *Store, c *hlc.Clock) error
	}{
		"Put": {keepOtherPlain, func(s *Store, c *hlc.Clock) error {
			_, err := s.Put(c, k, []byte("v"), false)
			return err
		}},
		"ApplyBatch": {keepOtherPlain, func(s *Store, c *hlc.Clock) error {
			return s.ApplyBatch(c, []Record{{Key: k, Value: []byte("v"), Stamp: c.Now()}})
		}},
		"Replace": {keepOtherPlain, func(s *Store, c *hlc.Clock) error {
			return s.Replace(c, []Record{{Key: k, Value: []byte("v"), Stamp: c.Now()}})
		}},
		"Get": {func(t *testing.T, s *Store, c *hlc.Clock) { mustPut(t, s, c, k, "v", false) }, func(s *Store, _ *hlc.Clock) error {
			r, ok, err := s.Get(k)
			if err == nil && (!ok || string(r.Value) != "v") {
				err = fmt.Errorf("Get(%v) = %+v, %v; want v", k, r, ok)
			}
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			c := newClock(clock.NewFake(epoch))
			tc.before(t, s, c)
			held, release := holdNextTx(t)
			done := make(chan error, 1)
			var call sync.WaitGroup
			call.Go(func() { done <- tc.call(s, c) })
			t.Cleanup(func() { release(); call.Wait() })
			<-held

			s.SetSealer(&fakeSealer{})
			if n, err := s.SealInPlace(); err != nil || n != 1 {
				t.Fatalf("SealInPlace while %s waits = %d, %v; want 1", name, n, err)
			}
			release()
			if err := <-done; err != nil {
				t.Fatalf("%s, which waited to begin while the sealer was set and SealInPlace ran: %v", name, err)
			}
			if !isSealed(t, s, k) {
				t.Errorf("%v is kept plain after %s, which waited to begin while the sealer was set and SealInPlace ran", k, name)
			}
		})
	}
}

// SealInPlace seals with the sealer set as its transactions begin, not the
// one set as it was called.
func TestSealInPlaceUsesTheSealerSetAsItBegins(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	mustPut(t, s, c, Key{KindWorkload, "plain"}, "v", false)
	asCalled, asBegun := &fakeSealer{}, &fakeSealer{}
	s.SetSealer(asCalled)
	held, release := holdNextTx(t)
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	var call sync.WaitGroup
	call.Go(func() {
		n, err := s.SealInPlace()
		done <- result{n, err}
	})
	t.Cleanup(func() { release(); call.Wait() })
	<-held

	s.SetSealer(asBegun)
	release()
	if r := <-done; r.err != nil || r.n != 1 {
		t.Fatalf("SealInPlace = %d, %v; want 1", r.n, r.err)
	}
	if got, want := [2]int64{asCalled.seals.Load(), asBegun.seals.Load()}, [2]int64{0, 1}; got != want {
		t.Errorf("SealInPlace sealed %d values with the sealer set as it was called, and %d with the one set as it began; want %d and %d", got[0], got[1], want[0], want[1])
	}
}

// FirstSealed finds the first value the store keeps sealed, kind by kind,
// from the headers alone: it opens no value, so it needs no sealer. A value
// kept plain, and a deletion marker, which holds no value, are not sealed.
func TestFirstSealed(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	first := func() (Key, bool) {
		t.Helper()
		k, ok, err := s.FirstSealed()
		if err != nil {
			t.Fatal(err)
		}
		return k, ok
	}
	if k, ok := first(); ok {
		t.Fatalf("FirstSealed on an empty store = %v; want none", k)
	}
	mustPut(t, s, c, Key{KindSetting, "plain"}, "v", false)
	sl := &fakeSealer{}
	s.SetSealer(sl)
	if _, err := s.Delete(c, Key{KindToken, "gone"}); err != nil {
		t.Fatal(err)
	}
	if k, ok := first(); ok {
		t.Fatalf("FirstSealed on a store that keeps a value plain and a deletion marker = %v; want none", k)
	}
	mustPut(t, s, c, Key{KindWorkload, "w"}, "v", false)
	mustPut(t, s, c, Key{KindSession, "s"}, "v", false)
	s.SetSealer(nil)
	if k, ok := first(); !ok || k != (Key{KindSession, "s"}) {
		t.Fatalf("FirstSealed with no sealer set = %v, %v; want %v, the first kind by kind", k, ok, Key{KindSession, "s"})
	}
	if n := sl.opens.Load(); n != 0 {
		t.Errorf("FirstSealed opened %d values; want none", n)
	}
}

// SealInPlace waits for a write already in its transaction, which loaded no
// sealer before SetSealer set one, and seals the value the write keeps
// plain. A look that did not wait for the write would find nothing plain,
// and leave the value so, with nothing to seal it after.
func TestSealInPlaceWaitsForAWriteUnderWay(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	k := Key{KindWorkload, "under-way"}
	inTx, proceed := make(chan struct{}), make(chan struct{})
	var free sync.Once
	letGo := func() { free.Do(func() { close(proceed) }) }
	wrote := make(chan error, 1)
	type result struct {
		n   int
		err error
	}
	sealed := make(chan result, 1)
	var calls sync.WaitGroup
	t.Cleanup(func() { letGo(); calls.Wait() })
	calls.Go(func() {
		wrote <- s.updateSealing(func(tx *bbolt.Tx, sl Sealer) error {
			close(inTx)
			<-proceed
			_, err := putWinners(tx, sl, []Record{{Key: k, Value: []byte("v"), Stamp: c.Now()}})
			return err
		})
	})
	<-inTx // the write holds bbolt's writer lock, with no sealer

	s.SetSealer(&fakeSealer{})
	calls.Go(func() {
		n, err := s.SealInPlace()
		sealed <- result{n, err}
	})
	select {
	case r := <-sealed:
		t.Fatalf("SealInPlace = %d, %v before the write under way committed; want it to wait for the write", r.n, r.err)
	case <-time.After(100 * time.Millisecond): // it waits for the writer lock, as it must
	}
	letGo()
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	if r := <-sealed; r.err != nil || r.n != 1 {
		t.Fatalf("SealInPlace once the write committed = %d, %v; want 1", r.n, r.err)
	}
	if !isSealed(t, s, k) {
		t.Errorf("%v is kept plain once SealInPlace has run", k)
	}
	if due, err := s.CompactionDue(); err != nil || !due {
		t.Errorf("CompactionDue = %v, %v; want true", due, err)
	}
}

// A write, of a value or a deletion marker, that replaces a live value kept
// plain, of a kind the sealer seals, while a sealer is set, leaves the plain
// value in a free page of the file: it sets the compaction mark in its
// transaction, as SealInPlace does. A write that replaces no plain value, or
// one the sealer does not seal, sets none.
func TestReplacingAPlainValueMarksCompaction(t *testing.T) {
	k, node := Key{KindWorkload, "w"}, Key{KindNode, "n"}
	plainAt := func(k Key) func(t *testing.T, s *Store, c *hlc.Clock) {
		return func(t *testing.T, s *Store, c *hlc.Clock) { mustPut(t, s, c, k, "plaintext", false) }
	}
	for name, tc := range map[string]struct {
		// before writes, with no sealer set, the record write replaces.
		before func(t *testing.T, s *Store, c *hlc.Clock)
		// write replaces it, with a sealer set.
		write func(s *Store, c *hlc.Clock) error
		due   bool
	}{
		"a plain value, replaced by Put": {plainAt(k), func(s *Store, c *hlc.Clock) error {
			_, err := s.Put(c, k, []byte("v"), false)
			return err
		}, true},
		"a plain value, deleted": {plainAt(k), func(s *Store, c *hlc.Clock) error {
			_, err := s.Delete(c, k)
			return err
		}, true},
		"a plain value, replaced by Replace": {plainAt(k), func(s *Store, c *hlc.Clock) error {
			return s.Replace(c, []Record{{Key: Key{KindSetting, "s"}, Value: []byte("v"), Stamp: c.Now()}})
		}, true},
		"a sealed value": {func(t *testing.T, s *Store, c *hlc.Clock) {
			s.SetSealer(&fakeSealer{})
			mustPut(t, s, c, k, "v", false)
			s.SetSealer(nil)
		}, func(s *Store, c *hlc.Clock) error {
			_, err := s.Put(c, k, []byte("v2"), false)
			return err
		}, false},
		"a deletion marker": {func(t *testing.T, s *Store, c *hlc.Clock) {
			mustPut(t, s, c, k, "plaintext", false)
			if _, err := s.Delete(c, k); err != nil {
				t.Fatal(err)
			}
		}, func(s *Store, c *hlc.Clock) error {
			_, err := s.Put(c, k, []byte("v"), false)
			return err
		}, false},
		"a plain value of a kind the sealer does not seal": {plainAt(node), func(s *Store, c *hlc.Clock) error {
			_, err := s.Put(c, node, []byte("v"), false)
			return err
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			c := newClock(clock.NewFake(epoch))
			tc.before(t, s, c)
			s.SetSealer(&fakeSealer{})
			if err := tc.write(s, c); err != nil {
				t.Fatal(err)
			}
			if due, err := s.CompactionDue(); err != nil || due != tc.due {
				t.Errorf("CompactionDue = %v, %v; want %v", due, err, tc.due)
			}
		})
	}
}

// SetSealer may be called while records are written and read; the race
// detector checks it.
func TestSetSealerConcurrently(t *testing.T) {
	s := newStore(t)
	c := newClock(clock.NewFake(epoch))
	sl := &fakeSealer{}
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			s.SetSealer(sl)
			s.SetSealer(nil)
		}
	})
	for i := range 100 {
		mustPut(t, s, c, Key{KindWorkload, fmt.Sprintf("w%d", i)}, "v", false)
		if _, err := s.Digest(); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
}
