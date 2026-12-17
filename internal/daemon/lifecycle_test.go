package daemon

import (
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/szatmary/homestead/examples"
	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// memberListOf returns the member list that core serves (join.Server.Members):
// its APPROVED and REMOVED node records and its live workload, assignment,
// erase and share records, with their stamps.
func memberListOf(t *testing.T, core *Core) join.MemberList {
	t.Helper()
	recs, err := core.Store().List(store.KindNode)
	if err != nil {
		t.Fatal(err)
	}
	var list join.MemberList
	for _, r := range recs {
		n, err := records.CheckedNode(r)
		if err != nil {
			t.Fatal(err)
		}
		if s := n.GetState(); s == pb.NodeState_NODE_STATE_APPROVED || s == pb.NodeState_NODE_STATE_REMOVED {
			list.Members = append(list.Members, nodefiles.Member{ID: uuid.MustParse(n.GetId()), Name: n.GetName(), CertPublicKey: n.GetCertPublicKey(), State: s, Priority: n.GetPriority()})
			list.Records = append(list.Records, r)
		}
	}
	if list.Workloads, err = core.Store().List(store.KindWorkload); err != nil {
		t.Fatal(err)
	}
	if list.Assignments, err = core.Store().List(store.KindAssignment); err != nil {
		t.Fatal(err)
	}
	if list.Erase, err = core.Store().List(store.KindErase); err != nil {
		t.Fatal(err)
	}
	if list.Shares, err = core.Store().List(store.KindShare); err != nil {
		t.Fatal(err)
	}
	return list
}

// promotion has first, which leads, rank worker AVOID, once it heard that
// the worker's Podman works, which a leader-eligible node needs, and returns
// the promotion that worker's taking of first's member list calls for, not
// yet made.
func promotion(t *testing.T, first, worker *Core) *roleChange {
	t.Helper()
	first.Table().Observe(membership.Heartbeat{From: worker.ID(), Report: membership.Report{Tier: 3, Checks: workloadtest.CanRun}, Wall: first.cfg.Clock.Now()})
	if err := first.UpdateMember(worker.ID(), MemberChange{Priority: new(pb.Priority_PRIORITY_AVOID)}); err != nil {
		t.Fatal(err)
	}
	var change *roleChange
	if err := worker.takeMembers(memberListOf(t, first)); !errors.As(err, &change) {
		t.Fatalf("the worker took a member list that ranks it with %v, want the promotion", err)
	}
	return change
}

// promoteWorker promotes worker, ranked AVOID by first, as Run does: it
// makes the promotion, and reloads what the worker keeps of its new store, as
// the next run of its tasks does as it starts. It then merges first's store
// into the worker's, as the worker's replicator does.
func promoteWorker(t *testing.T, first, worker *Core) {
	t.Helper()
	if err := promotion(t, first, worker).make(); err != nil {
		t.Fatal(err)
	}
	if err := worker.reload(); err != nil {
		t.Fatal(err)
	}
	mergeInto(t, first, worker)
}

// mergeInto gives to every record of from's store that wins against its own
// (store.ApplyBatch), and has it take them in, as a merge does.
func mergeInto(t *testing.T, from, to *Core) {
	t.Helper()
	recs, err := from.Store().NewerThan(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := to.held.Load()
	if err := h.store.ApplyBatch(h.hlc, recs); err != nil {
		t.Fatal(err)
	}
	if err := to.reload(); err != nil {
		t.Fatal(err)
	}
}

// deliverWrap has first's housekeeping wrap the data key for every
// leader-eligible node, and merges first's store, with the wrap for worker,
// into worker's.
func deliverWrap(t *testing.T, first, worker *Core) {
	t.Helper()
	if leading := newHousekeeping(first, first.held.Load()).round(t.Context(), true); !leading {
		t.Fatal("the first node does not lead, to run its housekeeping")
	}
	if !hasRecord(t, first, wrapKeyFor(t, first, worker.ID())) {
		t.Fatal("the first node's housekeeping wrote no wrap for the promoted worker")
	}
	mergeInto(t, first, worker)
}

// A promoted worker holds a store at once, seeded with the cluster's node
// records, but it is not eligible until its wrap of the data key arrives,
// which the leader's housekeeping writes: however long its probation has
// passed, without the wrap it never says it is eligible.
func TestPromotedNodeIsNotEligibleUntilItsWrapArrives(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	worker, dir := newWorker(t, first, fake)
	promoteWorker(t, first, worker)

	if l, err := nodefiles.LoadLocal(dir); err != nil || l.Priority != pb.Priority_PRIORITY_AVOID {
		t.Fatalf("node.json holds the priority %v (%v), want the rank the list gives, %v", l.Priority, err, pb.Priority_PRIORITY_AVOID)
	}
	if _, err := os.Stat(nodefiles.MembersPath(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the promoted worker's members.json: %v, want it deleted", err)
	}
	for _, id := range []uuid.UUID{first.ID(), worker.ID()} {
		mine, ok, err := worker.Store().Get(nodeKey(id))
		if err != nil || !ok {
			t.Fatalf("the promoted worker's store holds no record of node %s: %v", id, err)
		}
		if theirs, _, _ := first.Store().Get(nodeKey(id)); mine.Stamp != theirs.Stamp {
			t.Errorf("the promoted worker holds node %s's record stamped %+v, want the first node's stamp, %+v", id, mine.Stamp, theirs.Stamp)
		}
	}

	fake.Advance(worker.probationPeriod() + time.Second) // housekeeping held back
	if worker.status().Eligible {
		t.Fatal("the promoted worker is eligible with no wrap of the data key")
	}
	mergeInto(t, first, worker)
	if worker.status().Eligible {
		t.Fatal("the promoted worker is eligible with no wrap of the data key, after a merge")
	}
	deliverWrap(t, first, worker)
	if !worker.status().Eligible {
		t.Fatal("the promoted worker is not eligible once its wrap arrived, its probation past")
	}
	if _, err := worker.Keyring().OpenSecret(worker.Store(), secrets.SecretCAKey); err != nil {
		t.Fatalf("the promoted worker does not open the CA key with the data key from its wrap: %v", err)
	}
}

// A promoted worker starts its probation as it is promoted: the time it ran
// as a worker does not count.
func TestPromotedNodeServesItsProbationFromThePromotion(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	probation := first.probationPeriod()
	worker, _ := newWorker(t, first, fake)

	fake.Advance(probation - time.Second) // as a worker
	promoteWorker(t, first, worker)
	deliverWrap(t, first, worker)
	fake.Advance(2 * time.Second) // a probation since the worker started
	if worker.status().Eligible {
		t.Fatal("the promoted worker is eligible two seconds after its promotion")
	}
	fake.Advance(probation - 2*time.Second)
	if !worker.status().Eligible {
		t.Fatal("the promoted worker is not eligible once a probation has passed since its promotion")
	}
}

// A role change makes its steps in an order such that a crash at any point
// leaves files that NewCore accepts, as the priority in node.json says: it
// removes the file of the other role, which the change left, and logs that
// at Warn. A worker removes too the copy of the store that a compaction a
// crash cut short left, which holds the node's wrap of the data key.
func TestRoleChangeCutShortByACrash(t *testing.T) {
	// demotedThenCompacting leaves the files of a node that saved NEVER in a
	// demotion, and crashed in a compaction of its store, which ran first.
	demotedThenCompacting := func(t *testing.T, fake *clock.Fake) string {
		first, dir := bootstrapped(t, fake)
		members := memberListOf(t, first).Members
		for i := range members {
			members[i].Priority = pb.Priority_PRIORITY_NEVER
		}
		if _, err := first.demoteWith(first.held.Load(), members, uuid.New()); err != nil {
			t.Fatal(err)
		}
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		copied, err := os.ReadFile(nodefiles.StorePath(dir))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(nodefiles.StoreCompactPath(dir), copied, 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	// Each crash leaves the files of a node in dir, which it returns, as the
	// change left them, with nothing open.
	for _, tc := range []struct {
		name     string
		crash    func(t *testing.T, fake *clock.Fake) string
		worker   bool                    // what the node starts again as
		leftover func(dir string) string // the file removed: store.db, its compaction copy, or members.json
	}{
		{"promotion, after creating the store", func(t *testing.T, fake *clock.Fake) string {
			first, _ := bootstrapped(t, fake)
			worker, dir := newWorker(t, first, fake)
			list := memberListOf(t, first)
			if err := createStore(nodefiles.StorePath(dir), hlc.New(worker.ID(), fake, hlc.Stamp{}), list.Records); err != nil {
				t.Fatal(err)
			}
			return dir
		}, true, nodefiles.StorePath},
		{"promotion, after saving the rank", func(t *testing.T, fake *clock.Fake) string {
			first, _ := bootstrapped(t, fake)
			worker, dir := newWorker(t, first, fake)
			promotion(t, first, worker)
			return dir
		}, false, nodefiles.MembersPath},
		{"demotion, after saving the member list", func(t *testing.T, fake *clock.Fake) string {
			first, dir := bootstrapped(t, fake)
			if err := nodefiles.SaveMembers(dir, memberListOf(t, first).Members); err != nil {
				t.Fatal(err)
			}
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
			return dir
		}, false, nodefiles.MembersPath},
		{"demotion, after saving NEVER", func(t *testing.T, fake *clock.Fake) string {
			first, dir := bootstrapped(t, fake)
			members := memberListOf(t, first).Members
			for i := range members {
				members[i].Priority = pb.Priority_PRIORITY_NEVER
			}
			if _, err := first.demoteWith(first.held.Load(), members, uuid.New()); err != nil {
				t.Fatal(err)
			}
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
			return dir
		}, true, nodefiles.StorePath},
		{"demotion, after saving NEVER, in a compaction: the store", demotedThenCompacting, true, nodefiles.StorePath},
		{"demotion, after saving NEVER, in a compaction: its copy", demotedThenCompacting, true, nodefiles.StoreCompactPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := clock.NewFake(start)
			dir := tc.crash(t, fake)
			restarted, lines := newLoggingCore(t, dir, fake)
			if restarted.holdsStore() == tc.worker {
				t.Fatalf("the node starts again holding a store: %v; want it a worker: %v", restarted.holdsStore(), tc.worker)
			}
			if _, err := os.Stat(tc.leftover(dir)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s: %v, want it removed", tc.leftover(dir), err)
			}
			if got := lines.Take(); !slices.ContainsFunc(got, func(l string) bool {
				return strings.HasPrefix(l, "WARN removed a file left by a change of this node's role that did not finish") && strings.Contains(l, "file="+tc.leftover(dir))
			}) {
				t.Fatalf("logged %q, want a warning that names %s", got, tc.leftover(dir))
			}
		})
	}
}

// A change of a node record that UpdateMember or RemoveNode cannot make is an
// error that says why, and writes nothing. UpdateMember refuses a change that
// breaks a rule with errInvalidChange; both refuse a node that is not an
// APPROVED member with errNotApproved, saying what it is.
func TestNodeChangesThatAreRefused(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	pending := approve(t, first, pb.NodeState_NODE_STATE_PENDING).ID
	approved := approve(t, first, pb.NodeState_NODE_STATE_APPROVED).ID
	removed := approve(t, first, pb.NodeState_NODE_STATE_REMOVED).ID
	unknown := uuid.New()
	priority := func(p pb.Priority) MemberChange { return MemberChange{Priority: &p} }
	for _, tc := range []struct {
		name   string
		change func() error
		says   string
		is     error // the error it wraps
	}{
		{"no change", func() error { return first.UpdateMember(approved, MemberChange{}) }, "neither", errInvalidChange},
		{"an invalid priority", func() error { return first.UpdateMember(approved, priority(99)) }, "invalid priority", errInvalidChange},
		{"a malformed name", func() error { return first.UpdateMember(approved, MemberChange{Name: new("bad\nname")}) }, "control character", errInvalidChange},
		{"the priority of a PENDING node", func() error { return first.UpdateMember(pending, priority(pb.Priority_PRIORITY_AVOID)) }, "PENDING", errNotApproved},
		{"the name of a REMOVED node", func() error { return first.UpdateMember(removed, MemberChange{Name: new("gone")}) }, "REMOVED", errNotApproved},
		{"the priority of an unknown node", func() error { return first.UpdateMember(unknown, priority(pb.Priority_PRIORITY_AVOID)) }, "holds no record", errNotApproved},
		{"NEVER for an unknown node", func() error { return first.UpdateMember(unknown, priority(pb.Priority_PRIORITY_NEVER)) }, "holds no record", errNotApproved},
		{"the removal of a PENDING node", func() error { return first.RemoveNode(pending, false) }, "reject its join instead", errNotApproved},
		{"the removal of a REMOVED node", func() error { return first.RemoveNode(removed, false) }, "REMOVED already", errNotApproved},
		{"the removal of an unknown node", func() error { return first.RemoveNode(unknown, false) }, "holds no record", errNotApproved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, err := first.Store().Digest()
			if err != nil {
				t.Fatal(err)
			}
			err = tc.change()
			if err == nil || !strings.Contains(err.Error(), tc.says) || !errors.Is(err, tc.is) {
				t.Fatalf("the change = %v, want an error saying %q that is %v", err, tc.says, tc.is)
			}
			if after, err := first.Store().Digest(); err != nil || !slices.Equal(after, before) {
				t.Fatalf("the refused change changed the store (%v)", err)
			}
		})
	}
}

// UpdateMember changes an APPROVED node's name, its priority, or both, and
// keeps what it is not asked to change.
func TestUpdateMemberChangesWhatItIsAsked(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	peer := approve(t, first, pb.NodeState_NODE_STATE_APPROVED).ID
	for _, tc := range []struct {
		change   MemberChange
		name     string
		priority pb.Priority
	}{
		{MemberChange{Name: new("kitchen")}, "kitchen", pb.Priority_PRIORITY_NORMAL},
		{MemberChange{Priority: new(pb.Priority_PRIORITY_PREFER)}, "kitchen", pb.Priority_PRIORITY_PREFER},
		{MemberChange{Name: new("attic"), Priority: new(pb.Priority_PRIORITY_AVOID)}, "attic", pb.Priority_PRIORITY_AVOID},
	} {
		if err := first.UpdateMember(peer, tc.change); err != nil {
			t.Fatalf("UpdateMember(%+v) = %v", tc.change, err)
		}
		rec, ok, err := records.Node(first.Store(), peer)
		if err != nil || !ok {
			t.Fatalf("the record of the node = %v, %v", ok, err)
		}
		if rec.GetName() != tc.name || rec.GetPriority() != tc.priority {
			t.Errorf("after UpdateMember(%+v) the node is %q, %v; want %q, %v", tc.change, rec.GetName(), rec.GetPriority(), tc.name, tc.priority)
		}
	}
}

// unheldKeys returns the keys of the records of core's store that it wrote
// and that no store peer is known to hold (unheldWrites).
func unheldKeys(t *testing.T, core *Core) []store.Key {
	t.Helper()
	entries, err := core.unheldWrites(core.held.Load())
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]store.Key, len(entries))
	for i, d := range entries {
		keys[i] = d.Key
	}
	return keys
}

// The records a demoted node logs as lost (unheldWrites) are those it wrote,
// their stamps naming it, stamped after the start of its last merge that
// succeeded: no store peer is known to hold them. The store keeps that mark,
// so the node knows it as it starts again. Records another node wrote are
// not among them, nor is its own node record, which the peer that confirmed
// its demotion holds.
func TestUnheldWritesAreThoseSinceTheLastMerge(t *testing.T) {
	fake := clock.NewFake(start)
	first, dir := bootstrapped(t, fake)
	bootstrap := unheldKeys(t, first)
	if !slices.Contains(bootstrap, wrapKeyFor(t, first, first.ID())) {
		t.Fatalf("unheld before any merge = %v, want the node's bootstrap writes, its wrap among them", bootstrap)
	}
	if slices.Contains(bootstrap, nodeKey(first.ID())) {
		t.Fatalf("unheld = %v, want the node's own node record left out", bootstrap)
	}

	h := first.held.Load()
	if err := h.store.AdvanceMergeMark(first.stampedUpTo(h)); err != nil { // as a merge that succeeded does
		t.Fatal(err)
	}
	if got := unheldKeys(t, first); len(got) != 0 {
		t.Fatalf("unheld after a merge = %v, want none", got)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	core := newCore(t, dir, fake)
	if got := unheldKeys(t, core); len(got) != 0 {
		t.Fatalf("unheld after a merge, and a restart = %v, want none: the store keeps the mark", got)
	}

	fake.Advance(core.probationPeriod() + time.Second) // so that it leads again, and writes
	h = core.held.Load()
	theirs := store.Record{Key: store.Key{Kind: store.KindSecret, ID: "theirs"}, Value: []byte("v"), Stamp: hlc.Stamp{Wall: fake.Now().UnixMilli() + 1, Node: uuid.New()}}
	if err := h.store.ApplyBatch(h.hlc, []store.Record{theirs}); err != nil {
		t.Fatal(err)
	}
	setting := store.Key{Kind: store.KindSetting, ID: records.SettingProbationSeconds}
	if err := core.Write(setting, encode(t, &pb.SettingRecord{Name: records.SettingProbationSeconds, Value: "120"})); err != nil {
		t.Fatal(err)
	}
	if got := unheldKeys(t, core); !slices.Equal(got, []store.Key{setting}) {
		t.Fatalf("unheld after the merge, another node's write, and one of this node's = %v, want just this node's, %v", got, setting)
	}
}

// A resync leaves the store with a peer's records only, so the merge mark is
// the new clock's latest stamp: none of the records, this node's earlier
// writes among them, is unheld, and every later write is.
func TestResyncSetsTheMergeMarkToTheNewClock(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	if len(unheldKeys(t, core)) == 0 {
		t.Fatal("the node's bootstrap writes are held before any merge")
	}
	copied, err := core.Store().NewerThan(nil) // what a peer holds of the node's writes
	if err != nil {
		t.Fatal(err)
	}

	if err := core.replaceStore(core.held.Load(), copied); err != nil {
		t.Fatal(err)
	}
	h := core.held.Load()
	if mark, err := h.store.MergeMark(); err != nil || mark != h.hlc.Latest() || mark == (hlc.Stamp{}) {
		t.Fatalf("the merge mark after a resync = %+v, %v; want the new clock's latest stamp, %+v", mark, err, h.hlc.Latest())
	}
	if got := unheldKeys(t, core); len(got) != 0 {
		t.Fatalf("unheld after a resync = %v, want none: every record is a peer's copy", got)
	}
}

// A hand-off goes only to a store peer that holds the data key, one whose
// wrap the store holds (spec §12, "Role changes", step 1). Before the
// peer's wrap is written, the hand-off does not call it, and says why it
// found no peer; once it is, the hand-off merges with it. A round's error
// names every peer it passed over for having no wrap.
func TestHandOffSkipsAPeerWithoutTheDataKey(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	wrapped := withPeer(t, core, fake)
	ended, cancel := context.WithCancelCause(t.Context())
	cancel(errors.New("the test ends the hand-off after its first round"))

	_, err := core.bringUpToDate(ended, core.held.Load())
	if !errors.Is(err, ErrHandoffTimeout) || !strings.Contains(err.Error(), "no leader-eligible peer holds the data key") ||
		!strings.Contains(err.Error(), "passed over nodes ["+wrapped.String()+"]") || strings.Contains(err.Error(), "merge with node") {
		t.Fatalf("the hand-off to a peer with no wrap = %v, want ErrHandoffTimeout, saying that no peer holds the data key, naming the peer, with no call to it", err)
	}

	if leading := newHousekeeping(core, core.held.Load()).round(t.Context(), true); !leading {
		t.Fatal("the node does not lead, to run its housekeeping")
	}
	if !hasRecord(t, core, wrapKeyFor(t, core, wrapped)) {
		t.Fatal("the node's housekeeping wrote no wrap for its peer")
	}
	unwrapped := withPeer(t, core, fake)
	_, err = core.bringUpToDate(ended, core.held.Load())
	if !errors.Is(err, ErrHandoffTimeout) || strings.Contains(err.Error(), "no leader-eligible peer holds the data key") ||
		!strings.Contains(err.Error(), "merge with node "+wrapped.String()) || !strings.Contains(err.Error(), "passed over nodes ["+unwrapped.String()+"]") {
		t.Fatalf("the hand-off to a peer with a wrap, beside one without = %v, want ErrHandoffTimeout, with the merge with the first tried, and the second named as passed over", err)
	}
}

// Each refusal to end the last leader-eligible node says why it stays, and
// what to do, in sentences: it ends with the sentence the page and the API
// show (spec §7.3), once, and no sentence is cut by a colon.
func TestLastEligibleRefusalsReadAsSentences(t *testing.T) {
	const sentence = "At least one node must store the CA: turn it on for another node first."
	first, _ := bootstrapped(t, clock.NewFake(start))
	for name, refuse := range map[string]func() error{
		"UpdateNode": func() error {
			return first.UpdateNode(first.ID(), func(own *pb.NodeRecord) (*pb.NodeRecord, error) {
				own.Priority = pb.Priority_PRIORITY_NEVER
				return own, nil
			})
		},
		"Leave": func() error {
			_, err := first.Leave(t.Context(), false, false)
			return err
		},
	} {
		err := refuse()
		if !errors.Is(err, ErrLastEligible) {
			t.Fatalf("%s of the last leader-eligible node = %v, want ErrLastEligible", name, err)
		}
		if msg := err.Error(); !strings.HasSuffix(msg, sentence) || strings.Count(msg, sentence) != 1 || strings.Contains(msg, ".:") {
			t.Errorf("%s's refusal = %q, want it to end with %q, once, and no %q", name, msg, sentence, ".:")
		}
	}
}

// No change of a node record ends the eligibility of the cluster's last
// leader-eligible node, whoever makes it: UpdateNode refuses it with
// ErrLastEligible, as UpdateMember and RemoveNode do, and writes nothing.
func TestNoChangeEndsTheLastEligibility(t *testing.T) {
	first, _ := bootstrapped(t, clock.NewFake(start))
	for name, change := range map[string]func(own *pb.NodeRecord){
		"NEVER":   func(own *pb.NodeRecord) { own.Priority = pb.Priority_PRIORITY_NEVER },
		"REMOVED": func(own *pb.NodeRecord) { own.State = pb.NodeState_NODE_STATE_REMOVED },
	} {
		t.Run(name, func(t *testing.T) {
			before, err := first.Store().Digest()
			if err != nil {
				t.Fatal(err)
			}
			err = first.UpdateNode(first.ID(), func(own *pb.NodeRecord) (*pb.NodeRecord, error) {
				change(own)
				return own, nil
			})
			if !errors.Is(err, ErrLastEligible) {
				t.Fatalf("UpdateNode of the last leader-eligible node's record = %v, want ErrLastEligible", err)
			}
			if after, err := first.Store().Digest(); err != nil || !slices.Equal(after, before) {
				t.Fatalf("the refused change changed the store (%v)", err)
			}
		})
	}
}

// RemoveNode records an APPROVED node as REMOVED, sticky, so that no later
// change of it wins; a node already REMOVED is refused, and left as it is.
func TestRemoveNodeRecordsTheNodeRemoved(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	peer := approve(t, first, pb.NodeState_NODE_STATE_APPROVED).ID
	if err := first.RemoveNode(peer, false); err != nil {
		t.Fatal(err)
	}
	removed, ok, err := first.Store().Get(nodeKey(peer))
	if err != nil || !ok || !removed.Sticky {
		t.Fatalf("the removed node's record: %+v, %v, %v; want it live and sticky", removed, ok, err)
	}
	if n, _, err := records.Node(first.Store(), peer); err != nil || n.GetState() != pb.NodeState_NODE_STATE_REMOVED {
		t.Fatalf("the removed node's record is %v (%v), want REMOVED", n.GetState(), err)
	}
	if err := first.RemoveNode(peer, false); !errors.Is(err, errNotApproved) {
		t.Fatalf("removing a REMOVED node again = %v, want errNotApproved", err)
	}
	if again, _, _ := first.Store().Get(nodeKey(peer)); again.Stamp != removed.Stamp {
		t.Fatal("removing a REMOVED node again wrote its record again")
	}
}

// RemoveNode trims the node's record to its ID, its three public keys,
// REMOVED, and removed_at, when it was removed, stored sticky (spec §5.5):
// its name, hostname, facts and priority go.
func TestRemoveTrimsRecord(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	peer, err := nodefiles.NewIdentity("kitchen")
	if err != nil {
		t.Fatal(err)
	}
	approved := recordstest.NodeOf(t, peer, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
	approved.Facts = &pb.Facts{Os: "linux", Arch: "arm64", Cores: 4}
	putNode(t, first, approved)
	fake.Advance(time.Minute)
	removedAt := fake.Now()

	if err := first.RemoveNode(peer.ID, false); err != nil {
		t.Fatal(err)
	}
	wantTrimmed(t, first, approved, removedAt)
}

// wantTrimmed fails the test unless core's store holds the record of the
// node whose record was rec trimmed, as removal leaves it, removed at at:
// rec's ID and three public keys, REMOVED, and removed_at, stored sticky.
func wantTrimmed(t *testing.T, core *Core, rec *pb.NodeRecord, at time.Time) {
	t.Helper()
	r, ok, err := core.Store().Get(nodeKey(uuid.MustParse(rec.GetId())))
	if err != nil || !ok || !r.Sticky {
		t.Fatalf("the removed node's record: live %v, sticky %v (%v); want it live and sticky", ok, r.Sticky, err)
	}
	got := &pb.NodeRecord{}
	if err := proto.Unmarshal(r.Value, got); err != nil {
		t.Fatal(err)
	}
	want := &pb.NodeRecord{
		Id:            rec.GetId(),
		CertPublicKey: rec.GetCertPublicKey(),
		WrapPublicKey: rec.GetWrapPublicKey(),
		WebPublicKey:  rec.GetWebPublicKey(),
		State:         pb.NodeState_NODE_STATE_REMOVED,
		RemovedAt:     timestamppb.New(at),
	}
	if !proto.Equal(got, want) {
		// Without the keys, which are too long to read.
		keysKept := slices.Equal(got.GetCertPublicKey(), want.GetCertPublicKey()) &&
			slices.Equal(got.GetWrapPublicKey(), want.GetWrapPublicKey()) && slices.Equal(got.GetWebPublicKey(), want.GetWebPublicKey())
		got.CertPublicKey, got.WrapPublicKey, got.WebPublicKey = nil, nil, nil
		want.CertPublicKey, want.WrapPublicKey, want.WebPublicKey = nil, nil, nil
		t.Fatalf("the removed node's record, its keys aside, is {%v}, want {%v}; its three keys kept: %v", got, want, keysKept)
	}
}

// Only the leader writes, so a node that does not lead refuses every change
// of a node record, naming the leader, or saying there is none.
func TestNodeChangesNeedTheLeader(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	peer := withPeer(t, first, fake)
	promote(t, first, peer)
	for name, change := range map[string]func() error{
		"UpdateMember": func() error { return first.UpdateMember(peer, MemberChange{Priority: new(pb.Priority_PRIORITY_AVOID)}) },
		"UpdateMember NEVER of itself": func() error {
			return first.UpdateMember(first.ID(), MemberChange{Priority: new(pb.Priority_PRIORITY_NEVER)})
		},
		"RemoveNode":        func() error { return first.RemoveNode(peer, false) },
		"RemoveNode itself": func() error { return first.RemoveNode(first.ID(), false) },
	} {
		if err := change(); !errors.Is(err, ErrNotLeader) {
			t.Errorf("%s on a node that does not lead = %v, want ErrNotLeader", name, err)
		}
	}
}

// A promoted worker's store holds the workload, assignment and erase records
// its member list carried, with their stamps, as well as the node records.
func TestPromoteSeedsWorkloads(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	worker, _ := newWorker(t, first, fake)
	writeWorkload(t, first, "hello", examples.Hello())
	writeAssignment(t, first, "hello", worker.ID())
	writeErase(t, first, "old", start)
	keys := []store.Key{{Kind: store.KindWorkload, ID: "hello"}, {Kind: store.KindAssignment, ID: "hello"}, records.EraseKey("old", start)}
	want := make([]store.Record, len(keys))
	for i, key := range keys {
		r, ok, err := first.Store().Get(key)
		if err != nil || !ok {
			t.Fatalf("the first node's %s record: %v, %v", key.Kind, ok, err)
		}
		want[i] = r
	}
	if _, err := worker.promote(memberListOf(t, first), pb.Priority_PRIORITY_AVOID); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(nodefiles.StorePath(worker.cfg.DataDir))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i, key := range keys {
		got, ok, err := s.Get(key)
		if err != nil || !ok {
			t.Fatalf("the promoted worker's store holds no %s record %s: %v, %v", key.Kind, key.ID, ok, err)
		}
		if !reflect.DeepEqual(got, want[i]) {
			t.Fatalf("the promoted worker holds the %s %+v, want the first node's, with its stamp, %+v", key.Kind, got, want[i])
		}
	}
}
