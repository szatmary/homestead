package secrets

import (
	"errors"
	"testing"

	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
)

// A share's password opens with the key that sealed it, and only as the
// password of the share it was sealed for.
func TestSharePassword(t *testing.T) {
	f := newFixture(t)
	me := mustIdentity(t)
	dk := NewDataKey()
	f.wrapFor(t, dk, me)
	k := NewKeyring(me, cluster)
	mustRefresh(t, k, f.Store)

	const id = "6f1c2a4e-1b7d-4c39-9e0a-3f5b8d2c7a10"
	sealed, err := SealSharePassword(dk, id, "pw")
	if err != nil {
		t.Fatal(err)
	}
	share := records.Share{ID: id, ShareRecord: &pb.ShareRecord{Password: sealed, DataKeyId: dk.ID}}
	if got, err := k.OpenSharePassword(share); err != nil || got != "pw" {
		t.Fatalf("OpenSharePassword = %q, %v; want pw", got, err)
	}
	moved := records.Share{ID: "0b7e3c1d-5a2f-4e86-b1c4-9d0f6a3e2b57", ShareRecord: share.ShareRecord}
	if _, err := k.OpenSharePassword(moved); err == nil {
		t.Error("OpenSharePassword of a password moved to another share = nil error, want one")
	}
	other := records.Share{ID: id, ShareRecord: &pb.ShareRecord{Password: sealed, DataKeyId: NewDataKey().ID}}
	if _, err := k.OpenSharePassword(other); !errors.Is(err, ErrNoKey) {
		t.Errorf("OpenSharePassword under a key not held = %v, want ErrNoKey", err)
	}
}

// ShareLogins opens the password of every share whose key the node holds,
// and returns the others apart.
func TestShareLogins(t *testing.T) {
	f := newFixture(t)
	me := mustIdentity(t)
	held, other := NewDataKey(), NewDataKey()
	f.wrapFor(t, held, me)
	k := NewKeyring(me, cluster)
	mustRefresh(t, k, f.Store)
	put := func(id string, dk DataKey) {
		t.Helper()
		sealed, err := SealSharePassword(dk, id, "pw")
		if err != nil {
			t.Fatal(err)
		}
		value, err := records.ShareValue(records.Share{ID: id, ShareRecord: &pb.ShareRecord{Name: "Media " + id[:4], Machine: "nas.example", Share: "media", User: "alice", Password: sealed, DataKeyId: dk.ID}})
		if err != nil {
			t.Fatal(err)
		}
		f.PutRaw(t, records.ShareKey(id), value)
	}
	const opened, closed = "6f1c2a4e-1b7d-4c39-9e0a-3f5b8d2c7a10", "0b7e3c1d-5a2f-4e86-b1c4-9d0f6a3e2b57"
	put(opened, held)
	put(closed, other)

	logins, unopened, err := k.ShareLogins(f.Store)
	if err != nil {
		t.Fatal(err)
	}
	want := &pb.ShareLogin{Id: opened, Name: "Media 6f1c", Machine: "nas.example", Share: "media", User: "alice", Password: "pw"}
	if len(logins) != 1 || !proto.Equal(logins[opened], want) {
		t.Errorf("logins %v, want only %v", logins, want)
	}
	if len(unopened) != 1 || !errors.Is(unopened[closed], ErrNoKey) {
		t.Errorf("unopened %v, want %s with ErrNoKey", unopened, closed)
	}
}
