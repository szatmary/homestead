package daemon

import (
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/store/storetest"
)

// nodeRecord is a node record that passes records.CheckNodeRecord, with
// placeholder public keys: certificate key "cert-<id>".
func nodeRecord(id uuid.UUID, state pb.NodeState, priority pb.Priority) *pb.NodeRecord {
	return &pb.NodeRecord{
		Id:            id.String(),
		CertPublicKey: []byte("cert-" + id.String()),
		WrapPublicKey: []byte("wrap"),
		WebPublicKey:  []byte("web"),
		State:         state,
		Priority:      priority,
	}
}

func nodeKey(id uuid.UUID) store.Key { return store.Key{Kind: store.KindNode, ID: id.String()} }

// viewOf loads a member view for self from f's store.
func viewOf(t *testing.T, self uuid.UUID, f storetest.Fixture) *memberView {
	t.Helper()
	v := newMemberView(self)
	if err := v.load(f.Store); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestMemberViewAnswersFromTheNodeRecords(t *testing.T) {
	f := storetest.New(t)
	self, approved, pending, removed, unknown := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	f.Put(t, nodeKey(self), nodeRecord(self, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL))
	f.Put(t, nodeKey(approved), nodeRecord(approved, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_AVOID))
	f.Put(t, nodeKey(pending), nodeRecord(pending, pb.NodeState_NODE_STATE_PENDING, pb.Priority_PRIORITY_NORMAL))
	removedRecord := nodeRecord(removed, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_PREFER)
	f.Put(t, nodeKey(removed), removedRecord)
	v := viewOf(t, self, f)

	for _, tc := range []struct {
		name     string
		id       uuid.UUID
		lookup   ca.Membership
		priority pb.Priority
		member   bool
	}{
		{"no record", unknown, ca.NotMember(), pb.Priority_PRIORITY_UNSPECIFIED, false},
		{"a PENDING record", pending, ca.NotMember(), pb.Priority_PRIORITY_UNSPECIFIED, false},
		{"a REMOVED record", removed, ca.Removed(), pb.Priority_PRIORITY_UNSPECIFIED, false},
		{"an APPROVED record", approved, ca.Approved([]byte("cert-" + approved.String())), pb.Priority_PRIORITY_AVOID, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := v.lookup(tc.id); !reflect.DeepEqual(got, tc.lookup) {
				t.Errorf("lookup = %+v, want %+v", got, tc.lookup)
			}
			if priority, ok := v.member(tc.id); priority != tc.priority || ok != tc.member {
				t.Errorf("member = %v, %v; want %v, %v", priority, ok, tc.priority, tc.member)
			}
		})
	}
	if got := v.removed(); len(got) != 1 || got[0] != removed {
		t.Errorf("removed = %v, want [%s]", got, removed)
	}
}

func TestMemberViewOwnStatus(t *testing.T) {
	for _, tc := range []struct {
		name     string
		state    pb.NodeState
		priority pb.Priority
		ranked   bool
	}{
		{"approved and ranked", pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_PREFER, true},
		{"approved worker", pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NEVER, false},
		{"removed", pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := storetest.New(t)
			self := uuid.New()
			f.Put(t, nodeKey(self), nodeRecord(self, tc.state, tc.priority))
			if priority, ranked := viewOf(t, self, f).own(); priority != tc.priority || ranked != tc.ranked {
				t.Errorf("own = %v, %v; want %v, %v", priority, ranked, tc.priority, tc.ranked)
			}
		})
	}
}

// A view that cannot be loaded is an error, and the view stays as it was:
// a bad record is never taken for no record.
func TestMemberViewRefusesWhatItCannotLoad(t *testing.T) {
	for _, tc := range []struct {
		name  string
		spoil func(t *testing.T, f storetest.Fixture, self uuid.UUID)
		want  string
	}{
		{
			"no record of this node",
			func(t *testing.T, f storetest.Fixture, self uuid.UUID) {
				if _, err := f.Store.Delete(f.Clock, nodeKey(self)); err != nil {
					t.Fatal(err)
				}
			},
			"no node record of this node",
		},
		{
			"a record that does not decode",
			func(t *testing.T, f storetest.Fixture, _ uuid.UUID) {
				f.PutRaw(t, nodeKey(uuid.New()), []byte{0xff})
			},
			"decode node record",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := storetest.New(t)
			self, peer := uuid.New(), uuid.New()
			f.Put(t, nodeKey(self), nodeRecord(self, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL))
			f.Put(t, nodeKey(peer), nodeRecord(peer, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_AVOID))
			v := viewOf(t, self, f)

			tc.spoil(t, f, self)
			if err := v.load(f.Store); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("load = %v, want an error saying %q", err, tc.want)
			}
			if priority, ok := v.member(peer); !ok || priority != pb.Priority_PRIORITY_AVOID {
				t.Errorf("after the refused load, member(peer) = %v, %v; want the view as it was", priority, ok)
			}
		})
	}
}
