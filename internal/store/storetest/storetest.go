// Package storetest is the store fixture shared by tests of the packages that
// read and write typed records.
package storetest

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/store"
)

// node is the ID the fixture's clock stamps writes with.
var node = uuid.MustParse("00000000-0000-0000-0000-000000000001")

// Fixture is an empty store in a temporary directory and a clock to write
// to it with.
type Fixture struct {
	Store *store.Store
	Clock *hlc.Clock
}

// New opens a store that is closed when the test ends. Its clock runs on a
// fake wall clock that stays at 2026-12-03 12:00 UTC.
func New(t testing.TB) Fixture {
	t.Helper()
	return NewFor(t, node, clock.NewFake(time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)))
}

// NewFor opens a store that is closed when the test ends, for node id: its
// clock stamps writes with id and reads the time from wall.
func NewFor(t testing.TB, id uuid.UUID, wall clock.Clock) Fixture {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return Fixture{Store: s, Clock: hlc.New(id, wall, hlc.Stamp{})}
}

// Put writes m, encoded, as a non-sticky record at k.
func (f Fixture) Put(t testing.TB, k store.Key, m proto.Message) {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	f.PutRaw(t, k, b)
}

// PutRaw writes value as it is, as a non-sticky record at k.
func (f Fixture) PutRaw(t testing.TB, k store.Key, value []byte) {
	t.Helper()
	if _, err := f.Store.Put(f.Clock, k, value, false); err != nil {
		t.Fatal(err)
	}
}
