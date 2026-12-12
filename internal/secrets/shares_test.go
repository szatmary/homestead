package secrets

import (
	"errors"
	"testing"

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
