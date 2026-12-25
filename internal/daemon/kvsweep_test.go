package daemon

import (
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/servicesctl/servicestest"
	"github.com/szatmary/homestead/internal/store"
)

// The values of files no record names, which these tests put in the KV.
const (
	unnamedValueID = "0123456789abcdef0123456789abcdef"
	laterValueID   = "fedcba9876543210fedcba9876543210"
)

// sweepOnce runs one sweep of s, and fails the test unless it works and the
// KV then holds the files want, in any order.
func sweepOnce(t *testing.T, s *sweep[string], kv *servicestest.KV, want ...string) {
	t.Helper()
	if err := s.once(t.Context()); err != nil {
		t.Fatalf("a sweep: %v", err)
	}
	slices.Sort(want)
	if got := kv.IDs(); !slices.Equal(got, want) {
		t.Fatalf("after a sweep the KV holds %q, want %q", got, want)
	}
}

// The leader's sweep keeps a file that no secret record names until its
// next sweep, as it may be a value whose record is still to be written, and
// deletes it there if no record names it then either; a file whose record
// came by the next sweep it keeps, and a file a record names it keeps
// however many sweeps go by.
func TestTheSweepWaitsOneSweep(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	kv := serveKV(t, core)
	writeSecret(t, core, "app1/DB_PASSWORD", "db-9902")
	named := secretValueID(t, core, "app1/DB_PASSWORD")
	for _, id := range []string{unnamedValueID, laterValueID} {
		if err := core.kv().Put(t.Context(), id, []byte("a value whose record is yet to come")); err != nil {
			t.Fatal(err)
		}
	}
	sweep := core.newKVSweep(core.Store())
	sweepOnce(t, sweep, kv, named, unnamedValueID, laterValueID)

	var dk secrets.DataKey
	if err := core.WithStore(func(s *store.Store, k *secrets.Keyring) (err error) {
		dk, err = k.Current(s)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	k, rec, err := secrets.ValueRecord(dk, "app2/API_KEY", laterValueID)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(k, rec); err != nil {
		t.Fatal(err)
	}
	sweepOnce(t, sweep, kv, named, laterValueID)
	for range 3 {
		sweepOnce(t, sweep, kv, named, laterValueID)
	}
}

// A node that holds the store but doesn't lead sweeps nothing, and forgets
// the files its last sweep kept: a node that comes to lead starts with
// none, and so deletes nothing in its first sweep; a file no record names
// goes only at its second.
func TestASweepDeletesNothingWhileItsNodeDoesntLead(t *testing.T) {
	leader, member := settledMembers(t, slog.New(slog.DiscardHandler), slog.New(slog.DiscardHandler))
	served := map[uuid.UUID]*servicestest.KV{}
	for _, r := range []*running{leader, member} {
		served[r.member(t).ID()] = serveKVServices(t, servicesOf(r))
	}
	kv := served[copyInChargeOf(t, leader, member, records.KVName)]
	if err := leader.member(t).kv().Put(t.Context(), unnamedValueID, []byte("a value no record names")); err != nil {
		t.Fatal(err)
	}

	follower := member.member(t).newKVSweep(member.member(t).Store())
	follower.unnamed = map[string]bool{unnamedValueID: true}
	if err := follower.once(t.Context()); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("a sweep on the node that doesn't lead = %v, want ErrNotLeader", err)
	}
	if len(follower.unnamed) != 0 {
		t.Errorf("the node that doesn't lead keeps %v from its last sweep, want none", follower.unnamed)
	}
	if got := kv.IDs(); !slices.Equal(got, []string{unnamedValueID}) {
		t.Fatalf("after a sweep on the node that doesn't lead the KV holds %q, want %s still", got, unnamedValueID)
	}

	sweep := leader.member(t).newKVSweep(leader.member(t).Store()) // as a node that comes to lead has it
	sweepOnce(t, sweep, kv, unnamedValueID)
	sweepOnce(t, sweep, kv)
}

// The sweep waits for every node that holds the store: while one is away it
// deletes nothing, and forgets the files its last sweep kept, as the records
// of the values that node wrote may be still to come. Once every such node
// is back, a file no record names goes at the second sweep.
func TestTheSweepWaitsForEveryStoreNode(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	kv := serveKV(t, core)
	peer := approve(t, core, pb.NodeState_NODE_STATE_APPROVED) // a node that holds the store, not heard from
	if err := core.kv().Put(t.Context(), unnamedValueID, []byte("a value whose record is yet to come")); err != nil {
		t.Fatal(err)
	}

	sweep := core.newKVSweep(core.Store())
	sweep.unnamed = map[string]bool{unnamedValueID: true}
	if err := sweep.once(t.Context()); !errors.Is(err, errStoreNodesAway) || !strings.Contains(err.Error(), peer.ID.String()) {
		t.Fatalf("a sweep while a node that holds the store is away = %v, want errStoreNodesAway, naming it", err)
	}
	if len(sweep.unnamed) != 0 {
		t.Errorf("the sweep keeps %v from its last sweep while a node that holds the store is away, want none", sweep.unnamed)
	}
	if got := kv.IDs(); !slices.Equal(got, []string{unnamedValueID}) {
		t.Fatalf("after a sweep while a node that holds the store is away the KV holds %q, want %s still", got, unnamedValueID)
	}

	core.Table().Observe(membership.Heartbeat{From: peer.ID, Report: membership.Report{Tier: 2}, Wall: fake.Now()})
	sweepOnce(t, sweep, kv, unnamedValueID)
	sweepOnce(t, sweep, kv)
}
