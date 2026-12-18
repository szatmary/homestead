package daemon

import (
	"slices"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/clock"
)

// The leader's sweep keeps a file of the KV that no secret record names
// while it is up to ten minutes old, as it may be a value whose record is
// still to be written, and deletes it once older; a file a record names it
// keeps however old.
func TestTheSweepKeepsANewFileTenMinutes(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	kv := serveKV(t, core)
	writeSecret(t, core, "app1/DB_PASSWORD", "db-9902")
	named := secretValueID(t, core, "app1/DB_PASSWORD")
	const unnamed = "0123456789abcdef0123456789abcdef"
	if err := core.kv().Put(t.Context(), unnamed, []byte("a value whose record never came")); err != nil {
		t.Fatal(err)
	}
	sweep := func(after time.Duration, want ...string) {
		t.Helper()
		fake.Advance(after)
		if err := core.sweepKV(t.Context(), core.Store()); err != nil {
			t.Fatalf("sweepKV at %v: %v", fake.Elapsed(), err)
		}
		slices.Sort(want)
		if got := kv.ids(); !slices.Equal(got, want) {
			t.Fatalf("at %v the KV holds %q, want %q", fake.Elapsed(), got, want)
		}
	}
	sweep(9*time.Minute, named, unnamed)
	sweep(2*time.Minute, named)
	sweep(1000*time.Hour, named)
}
