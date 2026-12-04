package secrets

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

const (
	approved = pb.NodeState_NODE_STATE_APPROVED
	pending  = pb.NodeState_NODE_STATE_PENDING
	removed  = pb.NodeState_NODE_STATE_REMOVED

	prefer = pb.Priority_PRIORITY_PREFER
	normal = pb.Priority_PRIORITY_NORMAL
	avoid  = pb.Priority_PRIORITY_AVOID
	never  = pb.Priority_PRIORITY_NEVER
)

// housekeeping is a cluster as its leader's Housekeeper sees it: a store
// whose current data key the leader holds, and a write path that stores what
// the Housekeeper writes and deletes, and keeps their keys.
type housekeeping struct {
	fixture
	leader *nodefiles.Identity
	dk     DataKey
	h      *Housekeeper

	written, deleted []store.Key // by the run under way
}

// newHousekeeping returns a cluster of one node, the leader: APPROVED,
// NORMAL, and holding a wrap of the current data key.
func newHousekeeping(t *testing.T) *housekeeping {
	t.Helper()
	hk := &housekeeping{fixture: newFixture(t), leader: mustIdentity(t), dk: mustDataKey(t)}
	hk.setCurrent(t, hk.dk.ID)
	hk.putNode(t, hk.leader, approved, normal)
	hk.wrapFor(t, hk.dk, hk.leader)
	keyring := NewKeyring(hk.leader, cluster)
	mustRefresh(t, keyring, hk.Store)
	hk.h = &Housekeeper{
		Store: hk.Store, Keyring: keyring, Cluster: cluster,
		Write: func(k store.Key, value []byte, sticky bool) error {
			return hk.store(t, store.Record{Key: k, Value: value, Sticky: sticky}, &hk.written)
		},
		Delete: func(k store.Key) error {
			return hk.store(t, store.Record{Key: k, Deleted: true}, &hk.deleted)
		},
	}
	return hk
}

// store stores r as the leader's write path does, which takes only a record
// that records.Check accepts, and adds r's key to *done.
func (hk *housekeeping) store(t *testing.T, r store.Record, done *[]store.Key) error {
	t.Helper()
	if err := records.Check(r); err != nil {
		t.Errorf("the Housekeeper wrote a record that the leader's write path refuses: %v", err)
		return err
	}
	var err error
	if r.Deleted {
		_, err = hk.Store.Delete(hk.Clock, r.Key)
	} else {
		_, err = hk.Store.Put(hk.Clock, r.Key, r.Value, r.Sticky)
	}
	if err != nil {
		return err
	}
	*done = append(*done, r.Key)
	return nil
}

// run runs the Housekeeper once, which must succeed, and returns the keys it
// wrote and deleted.
func (hk *housekeeping) run(t *testing.T) (written, deleted []store.Key) {
	t.Helper()
	hk.written, hk.deleted = nil, nil
	if err := hk.h.Run(t.Context()); err != nil {
		t.Fatalf("Run = %v", err)
	}
	return hk.written, hk.deleted
}

// putNode stores the node record of id, in state and with priority, holding
// its three public keys. A REMOVED record is sticky, as a removal is.
func (f fixture) putNode(t *testing.T, id *nodefiles.Identity, state pb.NodeState, priority pb.Priority) {
	t.Helper()
	keys, err := id.PublicKeys()
	if err != nil {
		t.Fatal(err)
	}
	f.putNodeRecord(t, &pb.NodeRecord{
		Id: id.ID.String(), Name: id.Name,
		CertPublicKey: keys.Cert, WrapPublicKey: keys.Wrap, WebPublicKey: keys.Web,
		State: state, Priority: priority,
	})
}

func (f fixture) putNodeRecord(t *testing.T, n *pb.NodeRecord) {
	t.Helper()
	value, err := proto.Marshal(n)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Store.Put(f.Clock, store.Key{Kind: store.KindNode, ID: n.GetId()}, value, n.GetState() == removed); err != nil {
		t.Fatal(err)
	}
}

// addNode stores the node record of a new node, in state and with priority,
// and returns the node.
func (hk *housekeeping) addNode(t *testing.T, state pb.NodeState, priority pb.Priority) *nodefiles.Identity {
	t.Helper()
	id := mustIdentity(t)
	hk.putNode(t, id, state, priority)
	return id
}

// wrapKey is the store key of the wrap of the current data key for node.
func (hk *housekeeping) wrapKey(node uuid.UUID) store.Key {
	return store.Key{Kind: store.KindKeyWrap, ID: records.KeyWrapID(hk.dk.ID, node)}
}

// hasWrap reports whether the store holds a live wrap of the current data
// key for node.
func (hk *housekeeping) hasWrap(t *testing.T, node uuid.UUID) bool {
	t.Helper()
	_, ok, err := hk.Store.Get(hk.wrapKey(node))
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// Run wraps the data key for every node that records.CheckReplicator takes
// for leader-eligible, and for no other, and each wrap it writes unwraps for
// its node. The leader's own wrap, already there, is not written again.
func TestRunWrapsForEveryEligibleNode(t *testing.T) {
	hk := newHousekeeping(t)
	eligible := map[string]*nodefiles.Identity{
		"PREFER": hk.addNode(t, approved, prefer),
		"NORMAL": hk.addNode(t, approved, normal),
		"AVOID":  hk.addNode(t, approved, avoid),
	}
	others := map[string]*nodefiles.Identity{
		"a worker":       hk.addNode(t, approved, never),
		"a PENDING node": hk.addNode(t, pending, normal),
		"a REMOVED node": hk.addNode(t, removed, normal),
	}

	written, deleted := hk.run(t)
	for name, id := range eligible {
		keyring := NewKeyring(id, cluster)
		mustRefresh(t, keyring, hk.Store)
		if got, err := keyring.Get(hk.dk.ID); err != nil || got != hk.dk {
			t.Errorf("the APPROVED %s node holds %v, %v; want the data key, from the wrap Run wrote for it", name, got, err)
		}
	}
	for name, id := range others {
		if hk.hasWrap(t, id.ID) {
			t.Errorf("Run wrapped the data key for %s, which is not leader-eligible", name)
		}
	}
	if len(written) != len(eligible) || len(deleted) != 0 {
		t.Errorf("Run wrote %v and deleted %v; want a wrap for each of the %d leader-eligible nodes without one, and nothing deleted", written, deleted, len(eligible))
	}
}

func TestRunDeletesWrapsOfDemotedNode(t *testing.T) {
	hk := newHousekeeping(t)
	demoted := hk.addNode(t, approved, normal)
	hk.run(t)
	if !hk.hasWrap(t, demoted.ID) {
		t.Fatal("Run did not wrap the data key for the APPROVED NORMAL node")
	}

	hk.putNode(t, demoted, approved, never)
	written, deleted := hk.run(t)
	if want := []store.Key{hk.wrapKey(demoted.ID)}; !slices.Equal(deleted, want) || len(written) != 0 {
		t.Fatalf("after the node was made a worker, Run wrote %v and deleted %v; want its wrap deleted, %v, and nothing else", written, deleted, want)
	}
	if hk.hasWrap(t, demoted.ID) || !hk.hasWrap(t, hk.leader.ID) {
		t.Fatalf("after Run, the demoted node has a wrap: %v; the leader: %v; want only the leader", hk.hasWrap(t, demoted.ID), hk.hasWrap(t, hk.leader.ID))
	}
}

func TestRunDeletesWrapsOfRemovedNode(t *testing.T) {
	hk := newHousekeeping(t)
	gone := hk.addNode(t, approved, normal)
	hk.run(t)
	if !hk.hasWrap(t, gone.ID) {
		t.Fatal("Run did not wrap the data key for the APPROVED NORMAL node")
	}

	hk.putNode(t, gone, removed, normal)
	written, deleted := hk.run(t)
	if want := []store.Key{hk.wrapKey(gone.ID)}; !slices.Equal(deleted, want) || len(written) != 0 {
		t.Fatalf("after the node was removed, Run wrote %v and deleted %v; want its wrap deleted, %v, and nothing else", written, deleted, want)
	}
	if hk.hasWrap(t, gone.ID) || !hk.hasWrap(t, hk.leader.ID) {
		t.Fatalf("after Run, the removed node has a wrap: %v; the leader: %v; want only the leader", hk.hasWrap(t, gone.ID), hk.hasWrap(t, hk.leader.ID))
	}
}

// A wrap for a node the store holds no record of belongs to a node that is
// not leader-eligible, and is deleted like any other.
func TestRunDeletesWrapsOfANodeWithNoRecord(t *testing.T) {
	hk := newHousekeeping(t)
	stranger := mustIdentity(t)
	hk.wrapFor(t, hk.dk, stranger)

	written, deleted := hk.run(t)
	if want := []store.Key{hk.wrapKey(stranger.ID)}; !slices.Equal(deleted, want) || len(written) != 0 {
		t.Fatalf("Run wrote %v and deleted %v; want the wrap of the node with no record deleted, %v, and nothing else", written, deleted, want)
	}
}

func TestRunIsIdempotent(t *testing.T) {
	hk := newHousekeeping(t)
	hk.addNode(t, approved, prefer)
	demoted := hk.addNode(t, approved, normal)
	hk.wrapFor(t, hk.dk, demoted)
	hk.putNode(t, demoted, approved, never)
	if written, deleted := hk.run(t); len(written) != 1 || len(deleted) != 1 {
		t.Fatalf("the first run wrote %v and deleted %v; want one wrap written and one deleted", written, deleted)
	}

	if written, deleted := hk.run(t); len(written) != 0 || len(deleted) != 0 {
		t.Fatalf("a second run over the store the first left wrote %v and deleted %v; want nothing", written, deleted)
	}
}

// A leader whose own wrap does not unwrap does not hold the data key, so it
// cannot wrap it: Run returns ErrNoKey, naming the key, and writes and
// deletes nothing, not even the wraps it could delete without the key.
func TestRunWithoutTheDataKeyWritesNothing(t *testing.T) {
	hk := newHousekeeping(t)
	hk.addNode(t, approved, normal)
	gone := hk.addNode(t, removed, normal)
	hk.wrapFor(t, hk.dk, gone)
	hk.putUnusableWrap(t, hk.dk, hk.leader)
	if unusable, err := hk.h.Keyring.Refresh(hk.Store); err != nil || len(unusable) != 1 {
		t.Fatalf("Refresh = %v, %v; want the leader's own wrap reported as unusable", unusable, err)
	}

	err := hk.h.Run(t.Context())
	if !errors.Is(err, ErrNoKey) || !strings.Contains(err.Error(), hk.dk.ID) {
		t.Fatalf("Run = %v, want ErrNoKey naming data key %s", err, hk.dk.ID)
	}
	if len(hk.written) != 0 || len(hk.deleted) != 0 {
		t.Fatalf("Run wrote %v and deleted %v without the data key; want nothing", hk.written, hk.deleted)
	}
}

// A write or delete that fails, as the leader's do once it no longer leads,
// ends the run: Run returns the error, naming the node whose wrap it was.
func TestRunReturnsTheErrorOfAFailedWrite(t *testing.T) {
	notLeader := errors.New("this node is not leader")
	t.Run("write", func(t *testing.T) {
		hk := newHousekeeping(t)
		node := hk.addNode(t, approved, normal)
		hk.h.Write = func(store.Key, []byte, bool) error { return notLeader }
		if err := hk.h.Run(t.Context()); !errors.Is(err, notLeader) || !strings.Contains(err.Error(), node.ID.String()) {
			t.Fatalf("Run = %v, want the write's error, naming node %s", err, node.ID)
		}
	})
	t.Run("delete", func(t *testing.T) {
		hk := newHousekeeping(t)
		gone := hk.addNode(t, removed, normal)
		hk.wrapFor(t, hk.dk, gone)
		hk.h.Delete = func(store.Key) error { return notLeader }
		if err := hk.h.Run(t.Context()); !errors.Is(err, notLeader) || !strings.Contains(err.Error(), gone.ID.String()) {
			t.Fatalf("Run = %v, want the delete's error, naming node %s", err, gone.ID)
		}
	})
}

// A run whose context has ended stops before it writes or deletes anything.
func TestRunStopsWhenItsContextEnds(t *testing.T) {
	hk := newHousekeeping(t)
	hk.addNode(t, approved, normal)
	gone := hk.addNode(t, removed, normal)
	hk.wrapFor(t, hk.dk, gone)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := hk.h.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run with an ended context = %v, want %v", err, context.Canceled)
	}
	if len(hk.written) != 0 || len(hk.deleted) != 0 {
		t.Fatalf("Run with an ended context wrote %v and deleted %v; want nothing", hk.written, hk.deleted)
	}
}

// records.Check takes any wrapping key that is not empty, so a node record
// may hold one that is not a key at all. Run cannot wrap for that node, and
// returns the error naming it.
func TestRunFailsForANodeWhoseWrappingKeyDoesNotParse(t *testing.T) {
	hk := newHousekeeping(t)
	id := mustIdentity(t)
	keys, err := id.PublicKeys()
	if err != nil {
		t.Fatal(err)
	}
	hk.putNodeRecord(t, &pb.NodeRecord{
		Id: id.ID.String(), Name: id.Name,
		CertPublicKey: keys.Cert, WrapPublicKey: []byte("not a key"), WebPublicKey: keys.Web,
		State: approved, Priority: normal,
	})

	if err := hk.h.Run(t.Context()); err == nil || !strings.Contains(err.Error(), id.ID.String()) {
		t.Fatalf("Run = %v, want an error naming node %s, whose wrapping key does not parse", err, id.ID)
	}
	if len(hk.written) != 0 || len(hk.deleted) != 0 {
		t.Fatalf("Run wrote %v and deleted %v; want nothing", hk.written, hk.deleted)
	}
}
