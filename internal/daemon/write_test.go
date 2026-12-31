package daemon

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/szatmary/homestead/examples"
	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// twoRecords are a new container and the deletion of another, as a write
// of several records carries them.
func twoRecords(t *testing.T) []store.Record {
	t.Helper()
	return []store.Record{
		{Key: store.Key{Kind: store.KindWorkload, ID: "mediaserver"}, Value: workloadValue(t, examples.Hello())},
		{Key: store.Key{Kind: store.KindWorkload, ID: "immich-server"}, Deleted: true},
	}
}

// WriteRecords stores every record its next returns, deletions as markers,
// and returns the stamp of each, in order; next sees the store it writes
// to, and an error from it is returned as it is, with nothing written.
func TestWriteRecords(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	writeWorkload(t, core, "immich-server", examples.Hello())
	errRefused := errors.New("the test refuses this write")
	before, err := core.Store().Digest()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.WriteRecords(func(*store.Store) ([]store.Record, error) { return nil, errRefused }); !errors.Is(err, errRefused) {
		t.Fatalf("WriteRecords whose next fails = %v, want next's error", err)
	}
	if after, err := core.Store().Digest(); err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("after a WriteRecords whose next failed, the store is %+v (%v), want %+v", after, err, before)
	}

	var seen *store.Store
	recs := twoRecords(t)
	stamps, err := core.WriteRecords(func(s *store.Store) ([]store.Record, error) {
		seen = s
		return recs, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen != core.Store() {
		t.Errorf("next was given %p, want the node's store %p", seen, core.Store())
	}
	if len(stamps) != 2 {
		t.Fatalf("WriteRecords returned %d stamps, want 2", len(stamps))
	}
	for i, want := range recs {
		got, ok, err := core.Store().Lookup(want.Key)
		if err != nil || !ok || got.Deleted != want.Deleted || !reflect.DeepEqual(got.Value, want.Value) || got.Stamp != stamps[i] {
			t.Errorf("record %d in the store = %+v, %v, %v; want %+v at the stamp %v", i, got, ok, err, want, stamps[i])
		}
	}
}

// Every record is checked before any is written: one that records.Check
// refuses, or a node record, which UpdateNode alone writes for a caller,
// refuses them all.
func TestWriteRecordsChecksEveryRecordFirst(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	before, err := core.Store().Digest()
	if err != nil {
		t.Fatal(err)
	}
	good := twoRecords(t)[0]
	for what, bad := range map[string]store.Record{
		"a container with no file": {Key: store.Key{Kind: store.KindWorkload, ID: "x"}, Value: workloadValue(t, nil)},
		"a node record":            {Key: nodeKey(core.ID()), Value: encode(t, &pb.NodeRecord{})},
	} {
		if _, err := core.WriteRecords(func(*store.Store) ([]store.Record, error) { return []store.Record{good, bad}, nil }); err == nil {
			t.Errorf("WriteRecords with %s = nil, want an error", what)
		}
		if after, err := core.Store().Digest(); err != nil || !reflect.DeepEqual(after, before) {
			t.Errorf("after WriteRecords with %s, the store is %+v (%v), want %+v", what, after, err, before)
		}
	}
}

// The records of one write reach a node that follows the leader, as a
// single write's do.
func TestWriteRecordsReplicates(t *testing.T) {
	c := clock.NewFake(time.Now())
	leader := startDaemon(t, daemonConfig(t, shortDir(t), "leader", c))
	leader.initialized(t)
	joiner := joinedDaemon(t, leader, daemonConfig(t, shortDir(t), "joiner", c), pb.Priority_PRIORITY_NORMAL)
	core := leader.member(t)
	writeWorkload(t, core, "immich-server", examples.Hello())
	recs := twoRecords(t)
	stamps, err := core.WriteRecords(func(*store.Store) ([]store.Record, error) { return recs, nil })
	if err != nil {
		t.Fatal(err)
	}
	follower := joiner.member(t)
	joiner.await(t, "the joiner holds both records", func() bool {
		var got []hlc.Stamp
		err := follower.WithStore(func(s *store.Store, _ *secrets.Keyring) error {
			for _, r := range recs {
				rec, ok, err := s.Lookup(r.Key)
				if err != nil || !ok {
					return err
				}
				got = append(got, rec.Stamp)
			}
			return nil
		})
		return err == nil && reflect.DeepEqual(got, stamps)
	})
}
