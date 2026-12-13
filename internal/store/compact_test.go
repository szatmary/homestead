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

	"go.etcd.io/bbolt"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/hlc"
)

// sealedStoreFile writes, with no sealer, a store at path holding a workload
// whose value holds canary, and a node record; then seals it in place with
// sl and closes it. It returns the store's state and digest.
func sealedStoreFile(t *testing.T, path, canary string, sl Sealer) ([]Record, []DigestEntry) {
	t.Helper()
	s := openStore(t, path)
	c := newClock(clock.NewFake(epoch))
	mustPut(t, s, c, Key{KindWorkload, "web"}, `{"image":"`+canary+`"}`, false)
	mustPut(t, s, c, Key{KindNode, "n"}, "node", false)
	s.SetSealer(sl)
	if n, err := s.SealInPlace(); err != nil || n != 1 {
		t.Fatalf("SealInPlace = %d, %v; want 1", n, err)
	}
	want := state(t, s)
	digest, err := s.Digest()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return want, digest
}

// fileHolds reports whether the file at path holds b.
func fileHolds(t *testing.T, path string, b string) bool {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Contains(data, []byte(b))
}

// checkStore opens the store at path with sl, checks it holds want and
// digest and that no compaction is due, and closes it.
func checkStore(t *testing.T, path string, sl Sealer, want []Record, digest []DigestEntry) {
	t.Helper()
	s := openStore(t, path)
	s.SetSealer(sl)
	if got := state(t, s); !reflect.DeepEqual(got, want) {
		t.Errorf("state = %+v, want %+v", got, want)
	}
	if got, err := s.Digest(); err != nil || !reflect.DeepEqual(got, digest) {
		t.Errorf("Digest = %+v, %v; want %+v", got, err, digest)
	}
	if due, err := s.CompactionDue(); err != nil || due {
		t.Errorf("CompactionDue = %v, %v; want false", due, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

// noFile fails the test unless path is absent.
func noFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Stat(%s) = %v; want no file", path, err)
	}
}

// Sealing in place leaves the plain value it replaced in a free page of the
// file; Compact copies the file without its free pages, so no plaintext
// stays in it, and clears the compaction mark.
func TestCompactDropsFreedPlaintext(t *testing.T) {
	const canary = "canary-plaintext-0001"
	path := filepath.Join(t.TempDir(), "store.db")
	tmp := path + ".compact"
	sl := &fakeSealer{}
	want, digest := sealedStoreFile(t, path, canary, sl)
	if !fileHolds(t, path, canary) {
		t.Fatal("the sealed store's file does not hold the plain value it replaced, so this test shows nothing")
	}

	if err := Compact(path, tmp); err != nil {
		t.Fatal(err)
	}

	if fileHolds(t, path, canary) {
		t.Error("the compacted file still holds the plain value")
	}
	noFile(t, tmp)
	checkStore(t, path, sl, want, digest)
}

// writeLeftover leaves a store-like file at path, as a crash part way
// through an earlier Compact would, holding canary.
func writeLeftover(t *testing.T, path, canary string) {
	t.Helper()
	db, err := bbolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = db.Update(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucket([]byte("leftover"))
		if err != nil {
			return err
		}
		return b.Put([]byte(canary), []byte(canary))
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// A temp file a crash left behind is replaced, not added to. A Compact that
// fails before its rename leaves the store's file as it was, and removes its
// temp file.
func TestCompactCrashBeforeRename(t *testing.T) {
	const canary = "canary-leftover-0001"
	path := filepath.Join(t.TempDir(), "store.db")
	tmp := path + ".compact"
	sl := &fakeSealer{}
	want, digest := sealedStoreFile(t, path, "plain", sl)

	writeLeftover(t, tmp, canary)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("injected rename failure")
	rename = func(string, string) error { return failure }
	t.Cleanup(func() { rename = os.Rename })
	if err := Compact(path, tmp); !errors.Is(err, failure) || !strings.Contains(err.Error(), path) {
		t.Fatalf("Compact with a failing rename = %v; want an error naming %s wrapping %v", err, path, failure)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("the store's file changed under a Compact that failed (%v)", err)
	}
	noFile(t, tmp)

	writeLeftover(t, tmp, canary)
	rename = os.Rename
	if err := Compact(path, tmp); err != nil {
		t.Fatal(err)
	}
	if fileHolds(t, path, canary) {
		t.Error("the compacted file holds what the leftover temp file held")
	}
	noFile(t, tmp)
	checkStore(t, path, sl, want, digest)
}

// The compaction mark is kept in the file, so a node that stops before it
// compacts does so when it starts again.
func TestCompactionDueSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	sealedStoreFile(t, path, "plain", &fakeSealer{})

	s := openStore(t, path)
	if due, err := s.CompactionDue(); err != nil || !due {
		t.Fatalf("CompactionDue after a reopen = %v, %v; want true", due, err)
	}
}

// growFile grows the file of s, and bbolt's map of it, by a megabyte, which
// it then frees, so that the writes that follow take free pages and never
// map the file again: a new map waits for every open reader, so it would
// wait for ever for a reader the test itself holds.
func growFile(t *testing.T, s *Store, c *hlc.Clock) {
	t.Helper()
	k := Key{KindNode, "filler"}
	mustPut(t, s, c, k, strings.Repeat("x", 1<<20), false)
	if _, err := s.Delete(c, k); err != nil {
		t.Fatal(err)
	}
}

// removedCanary is the value of the i-th workload that
// TestFirstSealInPlaceCompacts removes before the store is sealed.
func removedCanary(i int) string { return fmt.Sprintf("canary-removed-%02d", i) }

// canariesIn returns how many of the n workloads' canaries the file at path
// holds.
func canariesIn(t *testing.T, path string, n int) int {
	t.Helper()
	held := 0
	for i := range n {
		if fileHolds(t, path, removedCanary(i)) {
			held++
		}
	}
	return held
}

// A running node always holds a read transaction open, for replication or a
// watch, so the pages a write frees stay unused while it is open: the plain
// values of records removed before the store was first sealed stay in the
// file (spec §2). The first SealInPlace on a store marks compaction even
// with nothing live to seal, and records that the store was sealed in
// place; Compact keeps that record. A later SealInPlace that seals nothing
// marks no compaction.
func TestFirstSealInPlaceCompacts(t *testing.T) {
	const removed = 20
	path := filepath.Join(t.TempDir(), "store.db")
	s := openStore(t, path)
	c := newClock(clock.NewFake(epoch))
	growFile(t, s, c)
	keys := make([]Key, removed)
	for i := range keys {
		keys[i] = Key{KindWorkload, fmt.Sprintf("w%02d", i)}
		mustPut(t, s, c, keys[i], removedCanary(i), false)
	}
	reader, err := s.db.Begin(false)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if _, err := s.Delete(c, k); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(reader.Rollback(), s.Close()); err != nil {
		t.Fatal(err)
	}

	sl := &fakeSealer{}
	s = openStore(t, path)
	s.SetSealer(sl)
	if n, err := s.SealInPlace(); err != nil || n != 0 {
		t.Fatalf("SealInPlace of a store with nothing live to seal = %d, %v; want 0", n, err)
	}
	if due, err := s.CompactionDue(); err != nil || !due {
		t.Fatalf("CompactionDue after the store's first SealInPlace = %v, %v; want true", due, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if canariesIn(t, path, removed) == 0 {
		t.Fatal("the file holds none of the removed workloads' plain values, so this test shows nothing")
	}

	if err := Compact(path, path+".compact"); err != nil {
		t.Fatal(err)
	}
	if n := canariesIn(t, path, removed); n != 0 {
		t.Errorf("the compacted file holds the plain values of %d of the %d removed workloads; want none", n, removed)
	}
	s = openStore(t, path)
	s.SetSealer(sl)
	if n, err := s.SealInPlace(); err != nil || n != 0 {
		t.Fatalf("SealInPlace of the compacted store = %d, %v; want 0", n, err)
	}
	if due, err := s.CompactionDue(); err != nil || due {
		t.Errorf("CompactionDue after a later SealInPlace that sealed nothing = %v, %v; want false", due, err)
	}
}

// Compact keeps, in its copy, the record that the store was sealed in place,
// and clears the compaction mark.
func TestCompactKeepsTheSealedMark(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	sealedStoreFile(t, path, "plain", &fakeSealer{})

	if err := Compact(path, path+".compact"); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, path)
	if sealed, err := s.SealedInPlace(); err != nil || !sealed {
		t.Errorf("SealedInPlace of the compacted store = %v, %v; want true", sealed, err)
	}
	if due, err := s.CompactionDue(); err != nil || due {
		t.Errorf("CompactionDue of the compacted store = %v, %v; want false", due, err)
	}
}

// SealedInPlace tells whether a store has been sealed in place once: not a
// new one, even with a sealer set, until its first SealInPlace.
func TestSealedInPlace(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "store.db"))
	s.SetSealer(&fakeSealer{})
	if sealed, err := s.SealedInPlace(); err != nil || sealed {
		t.Errorf("SealedInPlace of a new store = %v, %v; want false", sealed, err)
	}
	if _, err := s.SealInPlace(); err != nil {
		t.Fatal(err)
	}
	if sealed, err := s.SealedInPlace(); err != nil || !sealed {
		t.Errorf("SealedInPlace after the first SealInPlace = %v, %v; want true", sealed, err)
	}
}
