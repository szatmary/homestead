package records

import (
	"bytes"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/store"
)

// A synced record passes Check only under a container's name, with a node ID
// for its owner, a generation from 1, and a node ID or nothing for the owner
// before.
func TestCheckedSynced(t *testing.T) {
	owner, previous := uuid.New(), uuid.New()
	value := func(rec *pb.SyncedRecord) []byte {
		b, err := proto.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	runCheckCases(t, map[string]checkCase{
		"a first owner":            {r: store.Record{Key: SyncedKey("db"), Value: value(&pb.SyncedRecord{Owner: owner.String(), Generation: 1})}},
		"a later owner":            {r: store.Record{Key: SyncedKey("db"), Value: value(&pb.SyncedRecord{Owner: owner.String(), Generation: 4, Previous: previous.String()})}},
		"a deleted record":         {r: store.Record{Key: SyncedKey("db"), Deleted: true}},
		"a bad name":               {r: store.Record{Key: SyncedKey("Big DB"), Value: value(&pb.SyncedRecord{Owner: owner.String(), Generation: 1})}, wantErr: "may hold only"},
		"no owner":                 {r: store.Record{Key: SyncedKey("db"), Value: value(&pb.SyncedRecord{Generation: 1})}, wantErr: "is not a node ID"},
		"generation 0":             {r: store.Record{Key: SyncedKey("db"), Value: value(&pb.SyncedRecord{Owner: owner.String()})}, wantErr: "generations count from 1"},
		"a previous of no node":    {r: store.Record{Key: SyncedKey("db"), Value: value(&pb.SyncedRecord{Owner: owner.String(), Generation: 2, Previous: "hub1"})}, wantErr: "previous owner"},
		"a value that won't parse": {r: store.Record{Key: SyncedKey("db"), Value: []byte{0xff, 0xff, 0xff}}, wantErr: "decode synced record"},
		"a value too long":         {r: store.Record{Key: SyncedKey("db"), Value: bytes.Repeat([]byte{0}, maxSyncedRecordBytes+1)}, wantErr: "more than the 1024"},
	})
}

// The first owner of a container's Synced folders is generation 1, with no
// owner before; each owner after is one more, with the owner it follows.
func TestNextSynced(t *testing.T) {
	hub1, hub2 := uuid.New(), uuid.New()
	r, err := NextSynced("db", Synced{}, false, hub1)
	if err != nil {
		t.Fatal(err)
	}
	first, err := CheckedSynced(r)
	if want := (Synced{Name: "db", Owner: hub1, Generation: 1}); err != nil || first != want {
		t.Fatalf("the first record = %+v, %v; want %+v", first, err, want)
	}
	if r, err = NextSynced("db", first, true, hub2); err != nil {
		t.Fatal(err)
	}
	second, err := CheckedSynced(r)
	if want := (Synced{Name: "db", Owner: hub2, Generation: 2, Previous: hub1}); err != nil || second != want {
		t.Fatalf("the next record = %+v, %v; want %+v", second, err, want)
	}
}
