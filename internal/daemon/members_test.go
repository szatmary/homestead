package daemon

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/store/storetest"
)

// viewOf loads a member view for self from f's store.
func viewOf(t *testing.T, self uuid.UUID, f storetest.Fixture) *memberView {
	t.Helper()
	v := newMemberView(self)
	if left, err := v.load(f.Store); err != nil || len(left) != 0 {
		t.Fatalf("the first load = %v, %v; want no error, and no node to have left", left, err)
	}
	return v
}

func TestMemberViewAnswersFromTheNodeRecords(t *testing.T) {
	f := storetest.New(t)
	self, approved, pending, removed, unknown := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	f.Put(t, nodeKey(self), recordstest.Node(t, self, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL))
	approvedRecord := recordstest.Node(t, approved, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_AVOID)
	f.Put(t, nodeKey(approved), approvedRecord)
	f.Put(t, nodeKey(pending), recordstest.Node(t, pending, pb.NodeState_NODE_STATE_PENDING, pb.Priority_PRIORITY_NORMAL))
	f.Put(t, nodeKey(removed), recordstest.Node(t, removed, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_PREFER))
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
		{"an APPROVED record", approved, ca.Approved(approvedRecord.GetCertPublicKey()), pb.Priority_PRIORITY_AVOID, true},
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
}

// load reports the nodes that were APPROVED in the view before it and are not
// after it: removed, deleted, or set back to PENDING.
func TestMemberViewReportsTheNodesThatLeftTheMemberList(t *testing.T) {
	f := storetest.New(t)
	self, removed, deleted, demoted, stays, pending := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{self, removed, deleted, demoted, stays} {
		f.Put(t, nodeKey(id), recordstest.Node(t, id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL))
	}
	f.Put(t, nodeKey(pending), recordstest.Node(t, pending, pb.NodeState_NODE_STATE_PENDING, pb.Priority_PRIORITY_NORMAL))
	v := viewOf(t, self, f)

	f.Put(t, nodeKey(removed), recordstest.Node(t, removed, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL))
	if _, err := f.Store.Delete(f.Clock, nodeKey(deleted)); err != nil {
		t.Fatal(err)
	}
	f.Put(t, nodeKey(demoted), recordstest.Node(t, demoted, pb.NodeState_NODE_STATE_PENDING, pb.Priority_PRIORITY_NORMAL))
	f.Put(t, nodeKey(stays), recordstest.Node(t, stays, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_AVOID))
	f.Put(t, nodeKey(pending), recordstest.Node(t, pending, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL))
	newcomer := uuid.New()
	f.Put(t, nodeKey(newcomer), recordstest.Node(t, newcomer, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL))

	left, err := v.load(f.Store)
	if err != nil {
		t.Fatal(err)
	}
	want := map[uuid.UUID]bool{removed: true, deleted: true, demoted: true}
	if got := setOf(left); !maps.Equal(got, want) || len(left) != len(want) {
		t.Errorf("left = %v, want %v", left, slices.Collect(maps.Keys(want)))
	}
	if left, err := v.load(f.Store); err != nil || len(left) != 0 {
		t.Errorf("a second load of the same records = %v, %v; want no node to have left", left, err)
	}
}

func setOf(ids []uuid.UUID) map[uuid.UUID]bool {
	set := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

// own is this node's recorded priority, and whether it is ranked, while it is
// an APPROVED member. A REMOVED node has no rank, as a worker has none: own
// is NEVER, whether its record holds the priority it had, as one written
// before removal trimmed records does, or none, as a trimmed one (spec §5.5).
func TestMemberViewOwnStatus(t *testing.T) {
	for _, tc := range []struct {
		name     string
		record   func(self uuid.UUID) *pb.NodeRecord
		priority pb.Priority
		ranked   bool
	}{
		{"approved and ranked", func(self uuid.UUID) *pb.NodeRecord {
			return recordstest.Node(t, self, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_PREFER)
		}, pb.Priority_PRIORITY_PREFER, true},
		{"approved worker", func(self uuid.UUID) *pb.NodeRecord {
			return recordstest.Node(t, self, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NEVER)
		}, pb.Priority_PRIORITY_NEVER, false},
		{"removed before removal trimmed records", func(self uuid.UUID) *pb.NodeRecord {
			return recordstest.Node(t, self, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL)
		}, pb.Priority_PRIORITY_NEVER, false},
		{"removed, trimmed", func(self uuid.UUID) *pb.NodeRecord {
			return records.RemovedNode(recordstest.Node(t, self, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL), start)
		}, pb.Priority_PRIORITY_NEVER, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := storetest.New(t)
			self := uuid.New()
			f.Put(t, nodeKey(self), tc.record(self))
			if priority, ranked := viewOf(t, self, f).own(); priority != tc.priority || ranked != tc.ranked {
				t.Errorf("own = %v, %v; want %v, %v", priority, ranked, tc.priority, tc.ranked)
			}
		})
	}
}

// A store with no record of this node itself loads: the node runs outside
// the cluster, a non-member with no rank, and the view still answers for its
// peers.
func TestMemberViewWithoutThisNodesRecord(t *testing.T) {
	f := storetest.New(t)
	self, peer := uuid.New(), uuid.New()
	f.Put(t, nodeKey(self), recordstest.Node(t, self, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL))
	f.Put(t, nodeKey(peer), recordstest.Node(t, peer, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_AVOID))
	v := viewOf(t, self, f)
	if !v.holdsOwn() {
		t.Fatal("holdsOwn = false with this node's record in the store")
	}

	if _, err := f.Store.Delete(f.Clock, nodeKey(self)); err != nil {
		t.Fatal(err)
	}
	left, err := v.load(f.Store)
	if err != nil {
		t.Fatalf("load without this node's record = %v, want it loaded", err)
	}
	if !slices.Equal(left, []uuid.UUID{self}) {
		t.Errorf("left = %v, want this node, %v", left, self)
	}
	if v.holdsOwn() {
		t.Error("holdsOwn = true with no record of this node in the store")
	}
	if priority, ranked := v.own(); priority != pb.Priority_PRIORITY_NEVER || ranked {
		t.Errorf("own = %v, %v; want %v, false: a non-member has no rank", priority, ranked, pb.Priority_PRIORITY_NEVER)
	}
	if priority, ok := v.member(peer); !ok || priority != pb.Priority_PRIORITY_AVOID {
		t.Errorf("member(peer) = %v, %v; want %v, true", priority, ok, pb.Priority_PRIORITY_AVOID)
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
			f.Put(t, nodeKey(self), recordstest.Node(t, self, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL))
			f.Put(t, nodeKey(peer), recordstest.Node(t, peer, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_AVOID))
			v := viewOf(t, self, f)

			tc.spoil(t, f, self)
			if _, err := v.load(f.Store); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("load = %v, want an error saying %q", err, tc.want)
			}
			if priority, ok := v.member(peer); !ok || priority != pb.Priority_PRIORITY_AVOID {
				t.Errorf("after the refused load, member(peer) = %v, %v; want the view as it was", priority, ok)
			}
		})
	}
}
