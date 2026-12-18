package clustertest

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/examples"
	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
)

// Role changes, removal, leaving, and a clock that was ahead (spec §12).

// handedOff is what a leader that demotes or removes itself logs once it has
// written the change, before it has a peer confirm it (daemon.Core.handOff).
const handedOff = "this node's change of its own record is written: confirming it with a peer"

// setPriority has leader, which must lead, set n's priority to p.
func setPriority(t *testing.T, leader, n *Node, p pb.Priority) {
	t.Helper()
	if err := leader.Core.UpdateMember(n.Core.ID(), daemon.MemberChange{Priority: &p}); err != nil {
		t.Fatalf("%s sets the priority of %s to %v: %v", leader.Name, n.Name, p, err)
	}
}

// recordOf returns n's store's record of node id.
func recordOf(t *testing.T, n *Node, id uuid.UUID) *pb.NodeRecord {
	t.Helper()
	rec, ok, err := records.Node(n.Core.Store(), id)
	if err != nil || !ok {
		t.Fatalf("%s holds no record of node %s: %v", n.Name, id, err)
	}
	return rec
}

// hasStoreFile reports whether n's directory holds a store.
func hasStoreFile(t *testing.T, n *Node) bool {
	t.Helper()
	switch _, err := os.Stat(nodefiles.StorePath(n.dir)); {
	case err == nil:
		return true
	case errors.Is(err, fs.ErrNotExist):
		return false
	default:
		t.Fatal(err)
		return false
	}
}

// holdsAStore returns a condition that holds once n is ranked and holds its
// store: it was promoted, and runs again.
func holdsAStore(t *testing.T, n *Node) func() bool {
	return func() bool { return n.Core.Ranked() && hasStoreFile(t, n) }
}

// isWorker returns a condition that holds once n is a worker: its store is
// deleted, and it runs again.
func isWorker(t *testing.T, n *Node) func() bool {
	return func() bool { return !n.Core.Ranked() && !hasStoreFile(t, n) }
}

// inBackground runs call in a goroutine of its own, for a call that waits on
// the cluster's clock, and returns where its error comes, once every node
// has done what it can, the call included: what it waits on, it waits on
// from the clock's time now.
func (c *Cluster) inBackground(call func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- call() }()
	synctest.Wait()
	return done
}

// returned returns the error that a call inBackground returned, once every
// node has done what it can. A call that has not returned fails the test.
func (c *Cluster) returned(done <-chan error, what string) error {
	c.t.Helper()
	synctest.Wait()
	select {
	case err := <-done:
		return err
	default:
		c.t.Fatalf("%s has not returned", what)
		return nil
	}
}

// wiped fails the test unless n holds no cluster file, so that n, started
// again, is uninitialized: Run refuses to run it. Its services' volume,
// which the test keeps in n's directory, is looked at once its deletion,
// which goes on after the removal returned, is done (servicesContainer.Remove).
func (c *Cluster) wiped(n *Node) {
	c.t.Helper()
	if err := n.services.deleted(); err != nil {
		c.t.Fatal(err)
	}
	entries, err := os.ReadDir(n.dir)
	if err != nil {
		c.t.Fatal(err)
	}
	if len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		c.t.Fatalf("%s's directory holds %v, want no cluster file", n.Name, names)
	}
	core, err := daemon.NewCore(c.config(n))
	if err != nil {
		c.t.Fatal(err)
	}
	if err := core.Run(c.t.Context()); err == nil || !strings.Contains(err.Error(), "not initialized") {
		c.t.Fatalf("Run of %s, wiped, = %v; want it refused as not initialized", n.Name, err)
	}
}

// runs returns a condition that holds once n runs the container name.
func runs(n *Node, name string) func() bool {
	return func() bool { return n.engine.Unit(name).Active == "active" }
}

// keptRunning fails the test unless n's engine was asked neither to remove
// nor to start the container name since the last Take, and its unit is
// active since since, as it was.
func keptRunning(t *testing.T, n *Node, name string, since time.Time) {
	t.Helper()
	for _, call := range n.engine.Take() {
		if call == "Remove "+name || call == "Start "+name || call == "Restart "+name {
			t.Errorf("%s's engine was called %q, want %s left running", n.Name, call, name)
		}
	}
	if u := n.engine.Unit(name); u.Active != "active" || !u.ActiveSince.Equal(since) {
		t.Errorf("%s's unit of %s is %+v, want it active since %v, as it was", n.Name, name, u, since)
	}
}

// stillRunning fails the test if n has stopped.
func stillRunning(t *testing.T, n *Node) {
	t.Helper()
	select {
	case err := <-n.done:
		n.stop = nil
		t.Fatalf("%s stopped: %v", n.Name, err)
	default:
	}
}

// A worker that a leader ranks is promoted (spec §17 [9]): it creates its
// store, merges, and unwraps the data key from the wrap the leader's
// housekeeping writes for it. No call carries the data key itself (spec §17
// [16]). Its containers run on throughout: its store starts with the
// workload records too (spec §6.3). Once its probation has passed, with the
// others stopped, it leads, and opens the CA key.
func TestPromotedWorkerUnwrapsOwnKeyAndCanLead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, worker), "the worker does not take the first node to lead")
		writeWorkload(t, leader, "hello", examples.Hello())
		c.Eventually(runs(worker, "hello"), "the worker does not run hello")
		since := worker.engine.Unit("hello").ActiveSince
		worker.engine.Take()

		setPriority(t, leader, worker, pb.Priority_PRIORITY_AVOID)
		c.Eventually(holdsAStore(t, worker), "the worker made AVOID does not create its store")
		c.Advance(twoRounds) // the promoted node merges with the leader, and follows it
		c.Advance(workload.PassInterval)
		keptRunning(t, worker, "hello", since)
		dk, err := leader.Core.Keyring().Current(leader.Core.Store())
		if err != nil {
			t.Fatal(err)
		}
		wrap := store.Key{Kind: store.KindKeyWrap, ID: records.KeyWrapID(dk.ID, worker.Core.ID())}
		c.Eventually(holds(t, worker, wrap), "the promoted worker's wrap does not reach it")
		if got, want := opened(t, worker, secrets.SecretCAKey), opened(t, leader, secrets.SecretCAKey); got != want {
			t.Fatalf("the promoted worker opens %s to a value other than the leader's", secrets.SecretCAKey)
		}

		// The calls that carry the leader's records to the promoted worker,
		// made as the worker, from the start: none carries the data key.
		received := c.recordedCalls(t, worker, leader)
		for name, enc := range map[string][]byte{
			"raw":    dk.Key[:],
			"base64": []byte(base64.StdEncoding.EncodeToString(dk.Key[:])),
		} {
			if bytes.Contains(received, enc) {
				t.Fatalf("a response to the promoted worker carries the data key, %s", name)
			}
		}

		c.Advance(probation + oneRound)
		c.Stop(leader)
		c.Advance(11 * time.Second)
		c.Eventually(leads(worker, worker), "the promoted worker does not lead once the leader stops")
		if got := opened(t, worker, secrets.SecretCAKey); got == "" {
			t.Fatal("the promoted worker, leading, opens an empty CA key")
		}
		writeSecret(t, worker, "system/after", "v")
	})
}

// recordedCalls makes, as n, the calls that carry store records, to peer,
// asking for everything from the start: Merge, and the first message of the
// Members and Replicate streams. It returns every response body, as n would
// read it, decrypted, one after another.
func (c *Cluster) recordedCalls(t *testing.T, n, peer *Node) []byte {
	t.Helper()
	client := c.nodeClient(t, n.addr, nodeCertificate(t, n), n)
	rec := &recorder{}
	client.Transport = recordingTransport{next: client.Transport, rec: rec}
	peers := peerServiceOver(client, peer.addr)
	ctx, cancel := context.WithCancel(transport.WithPeer(t.Context(), peer.Core.ID()))
	defer cancel()

	if _, err := peers.Merge(ctx, &pb.MergeRequest{}); err != nil {
		t.Fatal(err)
	}
	members, err := peers.Members(ctx, &pb.MembersRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := members.Receive(); err != nil {
		t.Fatalf("the Members stream ended: %v", err)
	}
	replicate, err := peers.Replicate(ctx, &pb.ReplicateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := replicate.Receive(); err != nil {
		t.Fatalf("the Replicate stream ended: %v", err)
	}
	return rec.all()
}

// recorder keeps the response bodies a client reads.
type recorder struct {
	mu   sync.Mutex
	read []byte
}

func (r *recorder) add(p []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.read = append(r.read, p...)
}

func (r *recorder) all() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.read)
}

// recordingTransport passes each request on to next, and records the body
// of each response as it is read.
type recordingTransport struct {
	next http.RoundTripper
	rec  *recorder
}

func (rt recordingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := rt.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	resp.Body = recordingBody{ReadCloser: resp.Body, rec: rt.rec}
	return resp, nil
}

type recordingBody struct {
	io.ReadCloser
	rec *recorder
}

func (b recordingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.rec.add(p[:n])
	return n, err
}

// A promoted worker becomes a store peer of the leader at once, as a node
// that joins does: the leader leads on while the two merge, and writes (spec
// §12, "Eligibility and probation").
func TestPromotingAWorkerDoesNotUnseatTheLeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, worker), "the worker does not take the first node to lead")

		setPriority(t, leader, worker, pb.Priority_PRIORITY_AVOID)
		if !leader.Core.IsLeader() {
			t.Fatal("the leader does not lead once it has promoted a worker, which is its store peer now")
		}
		c.Eventually(holdsAStore(t, worker), "the worker made AVOID does not create its store")
		c.leadsThroughout(twoRounds, leader, leader, worker)
		c.Eventually(leads(leader, leader, worker), "the promoted node does not take the leader to lead")
		writeSecret(t, leader, "system/after-promotion", "v")
		c.Eventually(c.storesEqual(leader, worker), "the promoted worker does not follow the leader's write")
	})
}

// Once a leader-eligible node is removed (spec §17 [17]), the leader's
// housekeeping deletes its wrap, and it receives no store records: every
// call that carries them refuses it as removed.
func TestRemovingEligibleNodeDeletesItsWrap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		other := c.AddMember(pb.Priority_PRIORITY_AVOID, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, member, other), "the first node does not lead")
		dk, err := leader.Core.Keyring().Current(leader.Core.Store())
		if err != nil {
			t.Fatal(err)
		}
		wrap := store.Key{Kind: store.KindKeyWrap, ID: records.KeyWrapID(dk.ID, member.Core.ID())}
		c.Eventually(holds(t, other, wrap), "the member's wrap does not reach the other member")
		cert := nodeCertificate(t, member) // before the member deletes it

		if err := leader.Core.RemoveNode(member.Core.ID(), false); err != nil {
			t.Fatal(err)
		}
		for _, n := range []*Node{leader, other} {
			c.Eventually(func() bool { return !holds(t, n, wrap)() }, fmt.Sprintf("%s still holds the removed node's wrap", n.Name))
		}
		c.Advance(oneRound)
		if err := c.stoppedOnItsOwn(member); !errors.Is(err, daemon.ErrNodeRemoved) {
			t.Fatalf("the removed node stopped with %v, want daemon.ErrNodeRemoved", err)
		}

		writeSecret(t, leader, "system/after-removal", "v")
		peers := c.peerService(t, member.addr, cert, leader, leader.addr)
		ctx := transport.WithPeer(t.Context(), leader.Core.ID())
		if _, err := peers.Merge(ctx, &pb.MergeRequest{}); !errors.Is(err, transport.ErrRemoved) {
			t.Errorf("Merge from the removed node = %v, want transport.ErrRemoved", err)
		}
		stream, err := peers.Replicate(ctx, &pb.ReplicateRequest{})
		if err == nil {
			_, err = stream.Receive()
		}
		if !errors.Is(err, transport.ErrRemoved) {
			t.Errorf("Replicate from the removed node = %v, want transport.ErrRemoved", err)
		}
	})
}

// A removal made on one side of a split wins over a later change of the
// same record on the other (spec §17 [5]): REMOVED is sticky.
func TestRemovedOnOneSideStaysRemovedAfterHeal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		a := c.Init() // NORMAL, tier 2
		b := c.AddMember(pb.Priority_PRIORITY_PREFER, 2)
		x := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		all := []*Node{a, b, x}
		c.Advance(probation + oneRound)
		c.Eventually(leads(b, all...), "the PREFER node does not lead")

		c.Partition([]*Node{a}, []*Node{b, x})
		c.Advance(11 * time.Second)
		c.Eventually(leads(a, a), "the NORMAL node does not lead its side of the split")
		c.Eventually(leads(b, b, x), "the PREFER node does not lead its side of the split")

		if err := a.Core.RemoveNode(x.Core.ID(), false); err != nil {
			t.Fatal(err)
		}
		c.Advance(time.Second)
		updateNode(t, b, x, func(rec *pb.NodeRecord) { rec.Name = "renamed-later" })
		if removed, renamed := held(t, a, nodeKey(x.Core.ID())), held(t, b, nodeKey(x.Core.ID())); renamed.Stamp.Compare(removed.Stamp) <= 0 {
			t.Fatalf("the rename, 1s after the removal, is stamped %+v, not after the removal's %+v", renamed.Stamp, removed.Stamp)
		}

		c.HealAll()
		c.Advance(twoRounds)
		c.Eventually(c.storesEqual(a, b), "the stores differ after the split heals")
		for _, n := range []*Node{a, b} {
			if rec := recordOf(t, n, x.Core.ID()); rec.GetState() != pb.NodeState_NODE_STATE_REMOVED {
				t.Errorf("%s records the node as %v, named %q; want it REMOVED", n.Name, rec.GetState(), rec.GetName())
			}
		}
		if err := c.stoppedOnItsOwn(x); !errors.Is(err, daemon.ErrNodeRemoved) {
			t.Fatalf("the removed node stopped with %v, want daemon.ErrNodeRemoved", err)
		}
	})
}

// A leader that demotes itself hands off first (spec §17 [14]): the node
// that leads next holds what it wrote last, and the demotion, before the old
// leader deletes its store and runs on as a worker.
func TestDemoteLeaderHandsOffFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init() // NORMAL, tier 2
		next := c.AddMember(pb.Priority_PRIORITY_AVOID, 2)
		c.Advance(probation + oneRound)
		c.Eventually(leads(leader, leader, next), "the first node does not lead")

		writeSetting(t, leader, records.SettingProbationSeconds, "60")
		setting := held(t, leader, store.Key{Kind: store.KindSetting, ID: records.SettingProbationSeconds})
		if err := leader.Core.UpdateMember(leader.Core.ID(), daemon.MemberChange{Priority: new(pb.Priority_PRIORITY_NEVER)}); err != nil {
			t.Fatal(err)
		}
		if got := held(t, next, setting.Key); got.Stamp != setting.Stamp {
			t.Fatalf("the next leader holds the setting stamped %+v, want the old leader's last write, %+v", got.Stamp, setting.Stamp)
		}
		if p := recordOf(t, next, leader.Core.ID()).GetPriority(); p != pb.Priority_PRIORITY_NEVER {
			t.Fatalf("the next leader records the old leader at %v, want NEVER", p)
		}

		c.Eventually(isWorker(t, leader), "the demoted leader does not delete its store")
		c.Advance(twoRounds)
		c.Eventually(leads(next, next, leader), "the next node does not lead once the leader demoted itself")
		stillRunning(t, leader)
		savedPriority(t, leader, pb.Priority_PRIORITY_NEVER)
		if _, ok := cachedMembers(t, leader)[next.Core.ID()]; !ok {
			t.Fatal("the demoted leader's members.json does not hold the next leader")
		}
		discardedNothing(t, leader)
	})
}

// discardedNothing fails the test if n logged that it discards a record.
func discardedNothing(t *testing.T, n *Node) {
	t.Helper()
	if got := n.logged(slog.LevelWarn, "discard"); len(got) != 0 {
		t.Fatalf("%s, demoted with no split, logged records it discards: %q", n.Name, got)
	}
}

// A leader-eligible node that does not lead, demoted by the leader, learns
// its own record from the leader that now refuses its records, becomes a
// worker, and runs on; the leader's housekeeping deletes its wrap, and the
// leader leads on. It wrote nothing, so it loses nothing. It runs the
// container the leader wrote, as replication brings it, and runs it on
// throughout.
func TestDemotedFollowerBecomesAWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		member := c.AddMember(pb.Priority_PRIORITY_AVOID, 3)
		c.Advance(probation + oneRound)
		c.Eventually(leads(leader, leader, member), "the first node does not lead")
		writeWorkload(t, leader, "hello", examples.Hello())
		c.Eventually(runs(member, "hello"), "the ranked follower does not run the container the leader wrote")
		since := member.engine.Unit("hello").ActiveSince
		member.engine.Take()
		dk, err := leader.Core.Keyring().Current(leader.Core.Store())
		if err != nil {
			t.Fatal(err)
		}
		wrap := store.Key{Kind: store.KindKeyWrap, ID: records.KeyWrapID(dk.ID, member.Core.ID())}
		c.Eventually(holds(t, leader, wrap), "the leader holds no wrap for the member")

		setPriority(t, leader, member, pb.Priority_PRIORITY_NEVER)
		c.Advance(twoRounds)
		c.Eventually(isWorker(t, member), "the demoted member does not become a worker")
		stillRunning(t, member)
		savedPriority(t, member, pb.Priority_PRIORITY_NEVER)
		c.Eventually(func() bool { return !holds(t, leader, wrap)() }, "the leader still holds the demoted member's wrap")
		c.Advance(twoRounds)
		c.Eventually(leads(leader, leader, member), "the leader does not lead the demoted member")
		discardedNothing(t, member)
		c.Advance(workload.PassInterval)
		keptRunning(t, member, "hello", since)
	})
}

// A container whose record the leader deletes is removed from every node:
// from a ranked follower, as replication brings the deletion, and from a
// worker, as its member list does (spec §6.4, step 3).
func TestDeletedWorkloadIsRemovedEverywhere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		follower := c.AddMember(pb.Priority_PRIORITY_AVOID, 3)
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		c.Advance(probation + oneRound)
		c.Eventually(leads(leader, leader, follower, worker), "the first node does not lead")
		nodes := []*Node{leader, follower, worker}
		writeWorkload(t, leader, "hello", examples.Hello())
		for _, n := range nodes {
			c.Eventually(runs(n, "hello"), n.Name+" does not run hello")
		}

		if err := leader.Core.Delete(store.Key{Kind: store.KindWorkload, ID: "hello"}); err != nil {
			t.Fatal(err)
		}
		for _, n := range nodes {
			c.Eventually(func() bool { return len(n.engine.Files()) == 0 && !n.engine.Unit("hello").Found },
				n.Name+" still has hello once its record is deleted")
		}
	})
}

// A node demoted while it was stopped, with no split, finds out as it starts
// again: its first merge is refused, and it demotes itself. Every record it
// wrote while it led, the CA keys among them, its peer holds, and the store
// remembers the merges that told it so: it logs nothing as discarded.
func TestNodeDemotedWhileStoppedDiscardsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		a := c.Init() // NORMAL, tier 2: it writes the cluster's first records
		b := c.AddMember(pb.Priority_PRIORITY_PREFER, 2)
		c.Advance(probation + oneRound)
		c.Eventually(leads(b, a, b), "the PREFER node does not lead")
		c.Advance(twoRounds)

		c.Stop(a)
		setPriority(t, b, a, pb.Priority_PRIORITY_NEVER)
		c.Start(a)
		c.Advance(twoRounds)
		c.Eventually(isWorker(t, a), "the node demoted while stopped does not become a worker")
		stillRunning(t, a)
		discardedNothing(t, a)
	})
}

// A node that led its side of a split, and wrote there, and that the other
// side's leader demoted, loses those writes once the split heals: no peer
// takes records from a node set to never (spec §12, "A node demoted from the
// other side of a split"). Before it deletes its store, it logs how many
// records it loses, then the kind and ID of each.
func TestDemotedSplitLeaderLogsTheWritesItLoses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		a := c.Init() // NORMAL, tier 2
		b := c.AddMember(pb.Priority_PRIORITY_PREFER, 2)
		c.Advance(probation + oneRound)
		c.Eventually(leads(b, a, b), "the PREFER node does not lead")

		c.Partition([]*Node{a}, []*Node{b})
		c.Advance(11 * time.Second)
		c.Eventually(leads(a, a), "the NORMAL node does not lead its side of the split")
		c.Eventually(leads(b, b), "the PREFER node does not lead its side of the split")
		writeSecret(t, b, "system/only-b", "v")
		setPriority(t, a, b, pb.Priority_PRIORITY_NEVER)

		c.HealAll()
		c.Advance(twoRounds)
		c.Eventually(isWorker(t, b), "the demoted node does not become a worker")
		stillRunning(t, b)
		if holds(t, a, secretKey("system/only-b"))() {
			t.Fatal("the demoted node's write reached the other side's leader")
		}
		lost := b.logged(slog.LevelWarn, "discarded a record")
		if !slices.ContainsFunc(lost, func(l string) bool {
			return strings.Contains(l, "kind="+string(store.KindSecret)) && strings.Contains(l, "id=system/only-b")
		}) {
			t.Fatalf("the demoted node logged %q, want the kind and ID of only-b, which it lost", lost)
		}
		if got := b.logged(slog.LevelWarn, fmt.Sprintf("count=%d", len(lost))); len(got) != 1 {
			t.Fatalf("the demoted node logged %q, want one line that counts the %d records it lost", got, len(lost))
		}
	})
}

// The last leader-eligible node is refused its own demotion and removal
// (spec §17 [14]): nothing changes, and it leads on.
func TestDemoteLastEligibleRefused(t *testing.T) {
	testLastEligibleRefused(t, func(n *Node) error {
		return n.Core.UpdateMember(n.Core.ID(), daemon.MemberChange{Priority: new(pb.Priority_PRIORITY_NEVER)})
	})
}

func TestRemoveLastEligibleRefused(t *testing.T) {
	testLastEligibleRefused(t, func(n *Node) error { return n.Core.RemoveNode(n.Core.ID(), false) })
}

// testLastEligibleRefused checks that change, of the last leader-eligible
// node, beside a worker, is refused with daemon.ErrLastEligible, and changes
// nothing.
func testLastEligibleRefused(t *testing.T, change func(n *Node) error) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, worker), "the worker does not take the first node to lead")
		before, err := leader.Core.Store().Digest()
		if err != nil {
			t.Fatal(err)
		}

		if err := change(leader); !errors.Is(err, daemon.ErrLastEligible) {
			t.Fatalf("the change = %v, want daemon.ErrLastEligible", err)
		}
		c.Advance(twoRounds)
		if after, err := leader.Core.Store().Digest(); err != nil || !slices.Equal(after, before) {
			t.Fatalf("the refused change changed the store (%v)", err)
		}
		c.Eventually(leads(leader, leader, worker), "the last leader-eligible node does not lead on")
		stillRunning(t, leader)
	})
}

// A leader that demotes itself right after promoting a worker hands off to
// the promoted node, which holds its wrap of the data key by then (spec §12,
// "Role changes", step 1): the leader leads on as the promoted node becomes
// its store peer, and its housekeeping writes the wrap as the promotion is
// stored. A hand-off passes over a peer whose wrap is not written yet, as one
// that starts between the two writes would find:
// TestHandOffSkipsAPeerWithoutTheDataKey, in package daemon, shows that.
func TestLeaderHandsOffToTheWorkerItJustPromoted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, worker), "the worker does not take the first node to lead")

		setPriority(t, leader, worker, pb.Priority_PRIORITY_AVOID)
		c.Eventually(holdsAStore(t, worker), "the worker made AVOID does not create its store")
		if !leader.Core.IsLeader() {
			t.Fatal("the leader does not lead once the worker it promoted holds a store")
		}
		dk, err := leader.Core.Keyring().Current(leader.Core.Store())
		if err != nil {
			t.Fatal(err)
		}
		wrap := store.Key{Kind: store.KindKeyWrap, ID: records.KeyWrapID(dk.ID, worker.Core.ID())}
		if !holds(t, leader, wrap)() {
			t.Fatal("the leader's housekeeping has not written the promoted node's wrap")
		}

		demoted := c.inBackground(func() error {
			return leader.Core.UpdateMember(leader.Core.ID(), daemon.MemberChange{Priority: new(pb.Priority_PRIORITY_NEVER)})
		})
		c.Advance(twoRounds)
		if err := c.returned(demoted, "the demotion"); err != nil {
			t.Fatalf("the demotion = %v, want it handed off to the promoted node", err)
		}
		c.Eventually(isWorker(t, leader), "the old leader does not become a worker")
		c.Eventually(holds(t, worker, wrap), "the node handed off to holds no wrap of the data key")
		c.Advance(probation + 4*oneRound)
		c.Eventually(leads(worker, worker, leader), "the node handed off to does not lead once its probation has passed")
	})
}

// A leader that cannot complete its hand-off, because no peer is brought up
// to date in time or none confirms its removal, leaves with force anyway: it
// deletes its cluster files, and says to remove it on the web page.
func TestLeaderLeavesWithForceWhenItsHandOffFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		// fail makes leader's hand-off to peer fail, at the step it names.
		fail func(c *Cluster, leader, peer *Node)
		want error // the failure of the hand-off, which the leader logs
	}{
		{"timeout", func(c *Cluster, leader, peer *Node) {
			c.Cut(leader, peer)
			c.Advance(11 * time.Second)
			c.Eventually(leads(leader, leader), "the first node does not lead its side of the cut")
		}, daemon.ErrHandoffTimeout},
		{"unconfirmed", func(c *Cluster, leader, peer *Node) {
			leader.onLogged(handedOff, func() {
				if err := c.net.setCut(leader.addr, peer.addr, true); err != nil {
					c.t.Error(err)
				}
			})
		}, daemon.ErrHandoffUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := New(t)
				leader := c.Init() // NORMAL, tier 2
				peer := c.AddMember(pb.Priority_PRIORITY_AVOID, 2)
				c.Advance(probation + oneRound)
				c.Eventually(leads(leader, leader, peer), "the first node does not lead")
				tc.fail(c, leader, peer)

				var forced bool
				done := c.inBackground(func() (err error) {
					forced, err = leader.Core.Leave(t.Context(), true, false)
					return err
				})
				c.Advance(daemon.HandoffTimeout)
				if err := c.returned(done, "the leave"); err != nil || !forced {
					t.Fatalf("the leader leaving with force = forced %v, %v; want forced, and no error", forced, err)
				}
				if err := c.stoppedOnItsOwn(leader); !errors.Is(err, daemon.ErrNodeRemoved) {
					t.Fatalf("the leader forced out stopped with %v, want daemon.ErrNodeRemoved", err)
				}
				c.wiped(leader)
				got := leader.logged(slog.LevelWarn, "remove it on the web page")
				if len(got) != 1 || !strings.Contains(got[0], tc.want.Error()) {
					t.Fatalf("the leader forced out says %q, want it to say once to remove it on the web page, for %q", got, tc.want)
				}
			})
		})
	}
}

// A leader cut off from every leader-eligible peer brings none up to date
// within the hand-off's 30 seconds: its demotion fails, and nothing changes.
func TestHandoffTimeoutChangesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init() // NORMAL, tier 2
		peer := c.AddMember(pb.Priority_PRIORITY_AVOID, 2)
		c.Advance(probation + oneRound)
		c.Eventually(leads(leader, leader, peer), "the first node does not lead")
		c.Cut(leader, peer)
		c.Advance(11 * time.Second)
		c.Eventually(leads(leader, leader), "the first node does not lead its side of the cut")
		own := held(t, leader, nodeKey(leader.Core.ID()))

		done := c.inBackground(func() error {
			return leader.Core.UpdateMember(leader.Core.ID(), daemon.MemberChange{Priority: new(pb.Priority_PRIORITY_NEVER)})
		})
		c.Advance(daemon.HandoffTimeout - time.Second)
		select {
		case err := <-done:
			t.Fatalf("the demotion returned %v before the hand-off's 30 seconds passed", err)
		default:
		}
		c.Advance(time.Second)
		if err := c.returned(done, "the demotion"); !errors.Is(err, daemon.ErrHandoffTimeout) {
			t.Fatalf("the demotion = %v, want daemon.ErrHandoffTimeout", err)
		}
		if got := held(t, leader, own.Key); got.Stamp != own.Stamp {
			t.Fatal("the failed hand-off wrote the leader's own record")
		}
		if !hasStoreFile(t, leader) || !leader.Core.IsLeader() {
			t.Fatalf("after the failed hand-off the leader holds its store: %v, and leads: %v; want both", hasStoreFile(t, leader), leader.Core.IsLeader())
		}
	})
}

// A leader whose link to the peer it handed off to is cut right after it
// wrote its demotion, or its removal, reports the change written but
// unconfirmed, and keeps its files, until that peer confirms the change once
// the link is back: it then deletes its store, and runs on as a worker, or
// deletes all its cluster files, and stops.
func TestUnconfirmedHandoffKeepsFiles(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(n *Node) error
		state  pb.NodeState // of the leader's own record, once written
		// done waits for what follows the peer's confirmation.
		done func(c *Cluster, n *Node)
	}{
		{"demotion", func(n *Node) error {
			return n.Core.UpdateMember(n.Core.ID(), daemon.MemberChange{Priority: new(pb.Priority_PRIORITY_NEVER)})
		}, pb.NodeState_NODE_STATE_APPROVED,
			func(c *Cluster, n *Node) {
				c.Eventually(isWorker(c.t, n), "the old leader does not delete its store once the peer confirms its demotion")
			}},
		{"removal", func(n *Node) error { return n.Core.RemoveNode(n.Core.ID(), false) }, pb.NodeState_NODE_STATE_REMOVED,
			func(c *Cluster, n *Node) {
				if err := c.stoppedOnItsOwn(n); !errors.Is(err, daemon.ErrNodeRemoved) {
					c.t.Fatalf("the old leader stopped with %v once the peer confirmed its removal, want daemon.ErrNodeRemoved", err)
				}
				c.wiped(n)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := New(t)
				leader := c.Init() // NORMAL, tier 2
				peer := c.AddMember(pb.Priority_PRIORITY_AVOID, 2)
				c.Advance(probation + oneRound)
				c.Eventually(leads(leader, leader, peer), "the first node does not lead")
				c.moveChargeOff(t, leader, leader)

				leader.onLogged(handedOff, func() {
					if err := c.net.setCut(leader.addr, peer.addr, true); err != nil {
						t.Error(err)
					}
				})
				done := c.inBackground(func() error { return tc.change(leader) })
				c.Advance(daemon.HandoffTimeout)
				if err := c.returned(done, "the change"); !errors.Is(err, daemon.ErrHandoffUnconfirmed) {
					t.Fatalf("the change = %v, want daemon.ErrHandoffUnconfirmed", err)
				}
				if s := recordOf(t, leader, leader.Core.ID()).GetState(); s != tc.state {
					t.Fatalf("the leader records itself as %v after the hand-off wrote the change, want %v", s, tc.state)
				}
				c.Advance(twoRounds)
				if !hasStoreFile(t, leader) {
					t.Fatal("the leader deleted its store with no peer confirming the change")
				}
				stillRunning(t, leader)

				c.Heal(leader, peer)
				c.Advance(twoRounds)
				tc.done(c, leader)
			})
		})
	}
}

// A leader whose removal is written, but which no peer has confirmed, is
// asked to leave again (local.proto's Leave). It no longer leads, since its
// own record is REMOVED, so it asks its peers to remove it, as any member
// that does not lead does, and finds none. Without force it answers as it
// did the first time: its removal is written, but not confirmed. It keeps
// its files until the peer confirms the removal, once the link is back.
// With force it leaves at once.
func TestLeaveAgainBeforeTheRemovalIsConfirmed(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%v", force), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := New(t)
				leader := c.Init() // NORMAL, tier 2
				peer := c.AddMember(pb.Priority_PRIORITY_AVOID, 2)
				c.Advance(probation + oneRound)
				c.Eventually(leads(leader, leader, peer), "the first node does not lead")
				c.moveChargeOff(t, leader, leader)

				leader.onLogged(handedOff, func() {
					if err := c.net.setCut(leader.addr, peer.addr, true); err != nil {
						t.Error(err)
					}
				})
				var forced bool
				leave := func(force bool) <-chan error {
					return c.inBackground(func() error {
						var err error
						forced, err = leader.Core.Leave(t.Context(), force, false)
						return err
					})
				}
				done := leave(false)
				c.Advance(daemon.HandoffTimeout)
				if err := c.returned(done, "the first leave"); !errors.Is(err, daemon.ErrHandoffUnconfirmed) || forced {
					t.Fatalf("the first leave = forced %v, %v; want daemon.ErrHandoffUnconfirmed", forced, err)
				}
				if leader.Core.IsLeader() {
					t.Fatal("a leader whose own record is REMOVED still leads")
				}

				done = leave(force)
				c.Advance(oneRound)
				err := c.returned(done, "the second leave")
				if force {
					if err != nil || !forced {
						t.Fatalf("the second leave, with force = forced %v, %v; want forced, and no error", forced, err)
					}
					if err := c.stoppedOnItsOwn(leader); !errors.Is(err, daemon.ErrNodeRemoved) {
						t.Fatalf("the leader forced out stopped with %v, want daemon.ErrNodeRemoved", err)
					}
					c.wiped(leader)
					return
				}
				if !errors.Is(err, daemon.ErrHandoffUnconfirmed) || forced {
					t.Fatalf("the second leave = forced %v, %v; want daemon.ErrHandoffUnconfirmed, as the first", forced, err)
				}
				c.Advance(twoRounds)
				if !hasStoreFile(t, leader) {
					t.Fatal("the leader deleted its store with no peer confirming its removal")
				}
				stillRunning(t, leader)

				c.Heal(leader, peer)
				c.Advance(twoRounds)
				if err := c.stoppedOnItsOwn(leader); !errors.Is(err, daemon.ErrNodeRemoved) {
					t.Fatalf("the leader stopped with %v once the peer confirmed its removal, want daemon.ErrNodeRemoved", err)
				}
				c.wiped(leader)
			})
		})
	}
}

// A leader that leaves holds its role through its hand-off. Once the peer
// it hands off to holds its REMOVED record, the peer refuses the leader's
// calls as removed, which ends the leader's run before the hand-off confirms
// the removal; but the end of the run, which releases the store and deletes
// the files, waits for the leave. The leave then answers that the cluster
// confirmed the removal, and the files go only once it has returned.
func TestLeaderLeaveHoldsItsRoleThroughTheHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init() // NORMAL, tier 2
		peer := c.AddMember(pb.Priority_PRIORITY_AVOID, 2)
		c.Advance(probation + oneRound)
		c.Eventually(leads(leader, leader, peer), "the first node does not lead")
		c.moveChargeOff(t, leader, leader)

		written, proceed := make(chan struct{}), make(chan struct{})
		defer close(proceed) // so that a failing test leaves no hand-off waiting
		leader.onLogged(handedOff, func() {
			close(written)
			<-proceed
		})
		var forced bool
		done := make(chan error, 1)
		go func() {
			var err error
			forced, err = leader.Core.Leave(t.Context(), false, false)
			done <- err
		}()

		// Once the removal is written, the end of the leader's run may wait
		// on a mutex for the leave, which synctest.Wait (Advance, Eventually)
		// would wait for for ever. So, until the leave goes on, this spins
		// without it, for spinLimit of real time at most each time, and calls
		// tick, if it is not nil, once each realTick.
		spin := func(what string, until func() bool, tick func()) {
			for ticks := 0; !until(); runtime.Gosched() {
				if len(leader.done) > 0 {
					t.Fatalf("the leader's run ended while its leave was handing off; its directory holds a store: %v", hasStoreFile(t, leader))
				}
				select {
				case <-realTicks:
					if ticks++; time.Duration(ticks)*realTick >= spinLimit {
						t.Fatalf("still waiting, after %v, for %s", spinLimit, what)
					}
					if tick != nil {
						tick()
					}
				default:
				}
			}
		}
		spin("the leave's hand-off to write the leader's removal", closed(written), nil)
		// The peer may hold the record already: the leader streams each
		// record it writes to the peer, but its stream ends as it stops
		// leading (replication.Server's send), which its own member view
		// taking in the record brings about, and that may come first. A
		// leader that leaves makes no merge as its lead ends (replicate), so
		// the record would then reach the peer only through the hand-off's
		// confirmation, which waits for proceed. So the test applies the
		// record to the peer's store, as the stream does; a record the store
		// holds already changes nothing.
		removal := held(t, leader, nodeKey(leader.Core.ID()))
		latest, err := peer.Core.Store().Latest()
		if err != nil {
			t.Fatal(err)
		}
		if err := peer.Core.Store().ApplyBatch(hlc.New(peer.Core.ID(), peer.clock, latest), []store.Record{removal}); err != nil {
			t.Fatal(err)
		}
		// The peer refuses the leader's calls as removed once its member
		// view, which its peer checks read, holds the REMOVED record: the
		// view takes it in after the store, in a goroutine of its own
		// (watchStore). The leader calls again once the clock moves, and the
		// refusal ends its run, whose end waits, for the shutdown limit, for
		// the calls its port serves, for its services' removal, and then for
		// the role. So this moves the clock a second at a time, each once
		// the nodes have settled, so that each move follows what the nodes
		// did with the last, and not the passing of real time: at most
		// moveLimit, well within the hand-off's timeout, which the leave
		// still runs under.
		var moved time.Duration
		spin("the end of the leader's run to wait for the role in daemon.Core.release, as releaseWaits finds it in the goroutines' stacks", releaseWaits, func() {
			if !settled() || releaseWaits() {
				return
			}
			if moved >= moveLimit {
				t.Fatalf("the leader's run did not end within %v of the clock, its peer holding its REMOVED record", moveLimit)
			}
			c.clock.Advance(time.Second)
			moved += time.Second
		})
		if !hasStoreFile(t, leader) {
			t.Fatal("the leader deleted its files while its leave was handing off")
		}

		proceed <- struct{}{}
		if err := c.returned(done, "the leave"); err != nil || forced {
			t.Fatalf("the leader's leave = forced %v, %v; want the removal confirmed, and no error", forced, err)
		}
		if err := c.stoppedOnItsOwn(leader); !errors.Is(err, daemon.ErrNodeRemoved) {
			t.Fatalf("the leader stopped with %v, want daemon.ErrNodeRemoved", err)
		}
		c.wiped(leader)
	})
}

// spinLimit bounds each wait of a test that spins, in real time: a wait for
// what synctest.Wait would wait for for ever (a goroutine that waits on a
// mutex is not durably blocked), so a fake clock cannot bound it. A wait
// that outlasts it fails, naming what it waited for, long before go test's
// own timeout would end the tests.
const spinLimit = time.Minute

// moveLimit is how far TestLeaderLeaveHoldsItsRoleThroughTheHandoff moves
// the clock while it spins: ten rounds of heartbeats, two thirds of the
// hand-off's timeout, and more than a round and the shutdown limit, which
// the end of the leader's run needs. The leave's removal of the services
// deletes their data, and so kills them at once (podmanStopTimeout).
const moveLimit = 10 * oneRound

// realTick is the period of realTicks.
const realTick = 100 * time.Millisecond

// realTicks ticks each realTick of real time. It is made as the package
// starts, outside every synctest bubble, so no bubble's fake clock governs
// it: a bubble's clock stands still while its goroutines spin.
var realTicks = time.Tick(realTick)

// releaseWaits reports whether a goroutine waits, in daemon.Core.release, for
// a node's role (its roleMu): a release that a holder of the role holds off.
// Nothing the package exports shows it, so this reads it from the stacks of
// every goroutine.
func releaseWaits() bool {
	for _, g := range goroutines()[1:] {
		header, _, _ := strings.Cut(g, "\n")
		if strings.Contains(header, "[sync.RWMutex.Lock") && strings.Contains(g, "daemon.(*Core).release(") {
			return true
		}
	}
	return false
}

// settled reports whether every other goroutine of the caller's synctest
// bubble is blocked: durably, as synctest.Wait counts it, or on a mutex,
// which synctest.Wait does not count, and so waits for for ever. Nothing
// in the bubble then moves until its clock does, or a mutex's holder lets
// go. It reads the goroutines' stacks, whose headers say how each waits.
func settled() bool {
	gs := goroutines()
	self, ok := waitOf(gs[0])
	if !ok {
		panic("clustertest: settled is called outside a synctest bubble")
	}
	for _, g := range gs[1:] {
		w, ok := waitOf(g)
		if !ok || w.bubble != self.bubble {
			continue
		}
		durable := strings.HasSuffix(w.reason, " (durable)")
		onMutex := w.reason == "sync.Mutex.Lock" || w.reason == "sync.RWMutex.Lock" || w.reason == "sync.RWMutex.RLock"
		if !durable && !onMutex {
			return false
		}
	}
	return true
}

// goroutineWait is how a goroutine of a synctest bubble waits, as its
// stack's header says: "goroutine 7 [select (durable), synctest bubble 1]:",
// whose reason is "select (durable)", and whose bubble is "synctest bubble 1".
type goroutineWait struct{ reason, bubble string }

// waitOf returns how the goroutine whose stack is g waits; ok is false if it
// is in no synctest bubble.
func waitOf(g string) (w goroutineWait, ok bool) {
	header, _, _ := strings.Cut(g, "\n")
	_, inside, _ := strings.Cut(header, "[")
	inside, _, _ = strings.Cut(inside, "]")
	fields := strings.Split(inside, ", ")
	last := fields[len(fields)-1]
	if !strings.HasPrefix(last, "synctest bubble ") {
		return goroutineWait{}, false
	}
	return goroutineWait{reason: fields[0], bubble: last}, true
}

// goroutines returns the stack of every goroutine, the caller's first.
func goroutines() []string {
	buf := make([]byte, 1<<16)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return strings.Split(string(buf[:n]), "\n\n")
		}
		buf = make([]byte, 2*len(buf))
	}
}

// closed returns a condition that holds once ch is closed.
func closed(ch <-chan struct{}) func() bool {
	return func() bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
}

// A node that leaves is recorded as REMOVED, deletes its cluster files, and
// is uninitialized: joining again makes it a new node, with a new UUID,
// while its old record stays REMOVED (spec §17 [15]).
func TestLeaveThenJoinIsNewNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, member), "the first node does not lead")
		old := member.Core.ID()

		if forced, err := member.Core.Leave(t.Context(), false, false); err != nil || forced {
			t.Fatalf("leaving = forced %v, %v; want the cluster to record the removal, and no error", forced, err)
		}
		if err := c.stoppedOnItsOwn(member); !errors.Is(err, daemon.ErrNodeRemoved) {
			t.Fatalf("the node that left stopped with %v, want daemon.ErrNodeRemoved", err)
		}
		c.wiped(member)
		if s := recordOf(t, leader, old).GetState(); s != pb.NodeState_NODE_STATE_REMOVED {
			t.Fatalf("the leader records the node that left as %v, want REMOVED", s)
		}

		c.admit(member, pb.Priority_PRIORITY_NORMAL)
		if member.Core.ID() == old {
			t.Fatal("the node joined again with its old UUID")
		}
		if s := recordOf(t, leader, old).GetState(); s != pb.NodeState_NODE_STATE_REMOVED {
			t.Fatalf("the leader records the old node as %v once it joined again, want REMOVED", s)
		}
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, member), "the node that joined again does not take the first node to lead")
	})
}

// A node that leaves, as its user asked, logs no warning: the refusals of
// its peers that come as the cluster removes it are what it asked for, and
// its end is logged at Info.
func TestLeaveLogsNoWarning(t *testing.T) {
	for _, tc := range []struct {
		name     string
		priority pb.Priority
	}{
		{"a leader-eligible member", pb.Priority_PRIORITY_NORMAL},
		{"a worker", pb.Priority_PRIORITY_NEVER},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := New(t)
				leader := c.Init()
				member := c.AddMember(tc.priority, 3)
				c.Advance(oneRound)
				c.Eventually(leads(leader, leader, member), "the first node does not lead")

				if forced, err := member.Core.Leave(t.Context(), false, false); err != nil || forced {
					t.Fatalf("leaving = forced %v, %v; want the cluster to record the removal, and no error", forced, err)
				}
				if err := c.stoppedOnItsOwn(member); !errors.Is(err, daemon.ErrNodeRemoved) {
					t.Fatalf("the node that left stopped with %v, want daemon.ErrNodeRemoved", err)
				}
				if warned := member.logged(slog.LevelWarn, ""); len(warned) != 0 {
					t.Errorf("the node that left logged at Warn:\n%s", strings.Join(warned, "\n"))
				}
				if ended := member.logged(slog.LevelInfo, "no longer a member"); len(ended) != 1 {
					t.Errorf("the node that left logged its end at Info %d times, want once", len(ended))
				}
			})
		})
	}
}

// A worker removed while it was off finds out as it starts: refused as
// removed, it removes its containers before it deletes its cluster files, as
// a node that leaves does (spec §6.4, "Leaving"), and once its reconciler has
// stopped, so that none is written back.
func TestRemovedWhileOffRemovesItsContainersFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, worker), "the worker does not take the first node to lead")
		writeWorkload(t, leader, "hello", examples.Hello())
		c.Eventually(func() bool { return worker.engine.Unit("hello").Active == "active" }, "the worker does not run hello")

		c.Stop(worker)
		if err := leader.Core.RemoveNode(worker.Core.ID(), false); err != nil {
			t.Fatal(err)
		}
		worker.engine.Take()
		var filesThere atomic.Bool
		worker.engine.During("Remove hello", func(context.Context) error {
			_, err := nodefiles.LoadIdentity(worker.dir)
			filesThere.Store(err == nil)
			return nil
		})
		if err := c.StartRemoved(worker); !errors.Is(err, daemon.ErrNodeRemoved) {
			t.Fatalf("the removed worker stopped with %v, want daemon.ErrNodeRemoved", err)
		}
		if !filesThere.Load() {
			t.Error("the removed worker removed its containers once its files were deleted")
		}
		if files := worker.engine.Files(); len(files) != 0 {
			t.Errorf("the removed worker's machine holds the files %q, want none", files)
		}
		calls := worker.engine.Take()
		removal := []string{"Installed", "Remove hello", "Reload"}
		if len(calls) < len(removal) || !slices.Equal(calls[len(calls)-len(removal):], removal) {
			t.Errorf("as the removed worker started, its engine was called %q, want them to end with the removal %q, after which nothing", calls, removal)
		}
		c.wiped(worker)
	})
}

// A node that cannot reach its cluster cannot leave it, and stays a member;
// with force, it deletes its files anyway, and says to remove it on the web
// page.
func TestLeaveUnreachableNeedsForce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, worker), "the worker does not take the first node to lead")
		c.Cut(worker, leader)
		c.Advance(11 * time.Second)

		if _, err := worker.Core.Leave(t.Context(), false, false); !errors.Is(err, daemon.ErrNoLeaderAnswered) || !strings.Contains(err.Error(), "force") {
			t.Fatalf("leaving an unreachable cluster = %v, want daemon.ErrNoLeaderAnswered, naming force", err)
		}
		c.Advance(oneRound)
		stillRunning(t, worker)
		if _, err := nodefiles.LoadIdentity(worker.dir); err != nil {
			t.Fatalf("the worker that failed to leave lost its identity: %v", err)
		}

		if forced, err := worker.Core.Leave(t.Context(), true, false); err != nil || !forced {
			t.Fatalf("leaving an unreachable cluster with force = forced %v, %v; want forced, and no error", forced, err)
		}
		if err := c.stoppedOnItsOwn(worker); !errors.Is(err, daemon.ErrNodeRemoved) {
			t.Fatalf("the node forced out stopped with %v, want daemon.ErrNodeRemoved", err)
		}
		c.wiped(worker)
		if got := worker.logged(slog.LevelWarn, "remove it on the web page"); len(got) != 1 {
			t.Fatalf("the node forced out says %q, want it to say once to remove it on the web page", got)
		}
		if s := recordOf(t, leader, worker.Core.ID()).GetState(); s != pb.NodeState_NODE_STATE_APPROVED {
			t.Fatalf("the leader records the node forced out as %v, want it still APPROVED", s)
		}
	})
}

// leaveOutcome is what came of a node's leave.
type leaveOutcome struct {
	forced bool
	err    error
}

// startLeave has n leave, without force, until ctx ends, in the
// background: what came of it comes on the channel returned.
func startLeave(ctx context.Context, n *Node) <-chan leaveOutcome {
	left := make(chan leaveOutcome, 1)
	go func() {
		forced, err := n.Core.Leave(ctx, false, false)
		left <- leaveOutcome{forced, err}
	}()
	return left
}

// awaitLeave returns what came of n's leave, from left, as the cluster's
// clock moves on, failing the test if it takes longer than the planned
// moves may.
func (c *Cluster) awaitLeave(t *testing.T, n *Node, left <-chan leaveOutcome) leaveOutcome {
	t.Helper()
	for waited := time.Duration(0); waited <= daemon.RemovalMoveTimeout+time.Minute; waited += time.Second {
		select {
		case o := <-left:
			return o
		default:
			c.Advance(time.Second)
		}
	}
	t.Fatalf("%s's leave didn't return", n.Name)
	return leaveOutcome{}
}

// moveChargeOff has leader move the charge of each Synced folder in n's
// charge off n, as planned moves (daemon.Core.MoveSyncedOff), and returns
// once each new copy in charge has started, as the cluster's clock moves
// on. The registry's folder is in the first node's charge from the start:
// a test of what comes after a removal's moves moves it off first, so the
// removal has no move to wait for.
func (c *Cluster) moveChargeOff(t *testing.T, leader, n *Node) {
	t.Helper()
	done := c.inBackground(func() error { return leader.Core.MoveSyncedOff(t.Context(), n.Core.ID()) })
	for waited := time.Duration(0); waited <= daemon.RemovalMoveTimeout+time.Minute; waited += time.Second {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("moving the charge off %s: %v", n.Name, err)
			}
			return
		default:
			c.Advance(time.Second)
		}
	}
	t.Fatalf("the moves of the charge off %s didn't return", n.Name)
}

// leaveWaiting has n leave, without force, as the cluster's clock moves on,
// and returns what came of it (awaitLeave).
func (c *Cluster) leaveWaiting(t *testing.T, n *Node) (forced bool, err error) {
	t.Helper()
	o := c.awaitLeave(t, n, startLeave(t.Context(), n))
	return o.forced, o.err
}

// syncedCharge is a cluster of a leader, two more leader-eligible nodes,
// hub and spare, and a worker that runs db, a container with the Synced
// folder /data, whose copy in charge is hub's (putInCharge). The worker
// has written the file note in the folder, and every copy holds it.
func syncedCharge(t *testing.T) (c *Cluster, leader, hub, spare, worker *Node) {
	t.Helper()
	c = New(t)
	leader = c.Init()
	hub = c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
	spare = c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
	worker = c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
	c.Advance(oneRound)
	c.Eventually(leads(leader, leader, hub, spare, worker), "the first node does not lead")
	putInCharge(t, leader, "db", hub)
	writeWorkload(t, leader, "db", syncedFile(worker))
	c.Eventually(runs(worker, "db"), worker.Name+" does not run db")
	c.openSynced(t, worker, leader, "db", "/data").write("note", []byte("written before"))
	c.waitLevel(t, leader, "db", "/data", leader, hub, spare)
	return c, leader, hub, spare, worker
}

// chargeOn returns a condition: that leader's synced record of the
// container name puts n's copy in charge.
func chargeOn(t *testing.T, leader *Node, name string, n *Node) func() bool {
	return func() bool {
		r, ok := syncedRecord(t, leader, name)
		return ok && r.Owner == n.Core.ID()
	}
}

// A leader-eligible node in charge of a Synced folder leaves on the first
// try: it stays a member, following the store and running its services,
// as the leader moves the charge to another copy, which takes what it
// lacks from the node's before it opens. Only then is the node removed.
// The container, which ran on, reads what it wrote before.
func TestNodeLeavesOnceItsChargeMoved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, leader, hub, spare, worker := syncedCharge(t)
		if forced, err := c.leaveWaiting(t, hub); err != nil || forced {
			t.Fatalf("leaving = forced %v, %v; want the cluster to record the removal, and no error", forced, err)
		}
		if err := c.stoppedOnItsOwn(hub); !errors.Is(err, daemon.ErrNodeRemoved) {
			t.Fatalf("the node that left stopped with %v, want daemon.ErrNodeRemoved", err)
		}
		if s := recordOf(t, leader, hub.Core.ID()).GetState(); s != pb.NodeState_NODE_STATE_REMOVED {
			t.Errorf("the leader records the node that left as %v, want REMOVED", s)
		}
		r, _ := syncedRecord(t, leader, "db")
		if r.Owner == hub.Core.ID() || r.Previous != hub.Core.ID() {
			t.Fatalf("db's synced record is %+v, want its charge moved off the node that left", r)
		}
		if got := c.openSynced(t, worker, spare, "db", "/data").read("note"); string(got) != "written before" {
			t.Errorf("after the node in charge left, db reads %q, want what it wrote before", got)
		}
	})
}

// A node whose charge of a Synced folder no other copy can take, as the
// leader's Podman doesn't work and the other copy's node is off, isn't
// removed, and stays a member, in charge; with force, it leaves all the
// same, and the leader records its removal.
func TestNodeLeaveWaitsForItsChargeUnlessForced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, leader, hub, spare, _ := syncedCharge(t)
		c.block(t, leader, leader)
		c.Stop(spare)
		c.Advance(11 * time.Second)
		_, err := c.leaveWaiting(t, hub)
		if nm, ok := errors.AsType[*join.NotMovedError](err); !ok || nm.Words != "db didn't move" {
			t.Fatalf("leaving = %v, want a join.NotMovedError saying %q", err, "db didn't move")
		}
		c.Advance(oneRound)
		stillRunning(t, hub)
		if !chargeOn(t, leader, "db", hub)() {
			t.Errorf("db's charge moved off %s, which no other copy could take", hub.Name)
		}
		if s := recordOf(t, leader, hub.Core.ID()).GetState(); s != pb.NodeState_NODE_STATE_APPROVED {
			t.Fatalf("the leader records the node that didn't leave as %v, want APPROVED", s)
		}
		if forced, err := hub.Core.Leave(t.Context(), true, false); err != nil || forced {
			t.Fatalf("leaving with force = forced %v, %v; want the cluster to record the removal, and no error", forced, err)
		}
		if err := c.stoppedOnItsOwn(hub); !errors.Is(err, daemon.ErrNodeRemoved) {
			t.Fatalf("the node that left stopped with %v, want daemon.ErrNodeRemoved", err)
		}
		if s := recordOf(t, leader, hub.Core.ID()).GetState(); s != pb.NodeState_NODE_STATE_REMOVED {
			t.Errorf("the leader records the node that left by force as %v, want REMOVED", s)
		}
	})
}

// A node whose charge of a Synced folder moves to another copy, which
// doesn't start in charge in time, as it can't reach the node to take
// what it lacks, isn't removed: the leave says so at once, and doesn't go
// on to ask for its removal. The node stays a member.
func TestNodeLeaveFailsWhileItsNewCopyInChargeDoesntStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, leader, hub, spare, _ := syncedCharge(t)
		c.block(t, leader, leader)
		c.Cut(hub, spare)
		_, err := c.leaveWaiting(t, hub)
		want := "db didn't start on " + recordOf(t, leader, spare.Core.ID()).GetName()
		if nm, ok := errors.AsType[*join.NotMovedError](err); !ok || nm.Words != want {
			t.Fatalf("leaving = %v, want a join.NotMovedError saying %q", err, want)
		}
		c.Advance(oneRound)
		stillRunning(t, hub)
		if s := recordOf(t, leader, hub.Core.ID()).GetState(); s != pb.NodeState_NODE_STATE_APPROVED {
			t.Fatalf("the leader records the node that didn't leave as %v, want APPROVED", s)
		}
	})
}

// A Synced folder put in a node's charge while the leader moves its others
// off it, one no other copy can take, as the other copies' nodes are
// blocked, keeps it a member: the node departs once its moves are done,
// but its removal, which the leader then refuses, naming the container,
// doesn't come. The node stays, and follows its cluster again.
func TestNodeStaysWhenItsRemovalIsRefusedAfterItsMoves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, leader, hub, spare, worker := syncedCharge(t)
		c.block(t, leader, leader)
		c.Cut(hub, spare)
		left := startLeave(t.Context(), hub)
		c.Eventually(chargeOn(t, leader, "db", spare), "db's charge does not move off the node that leaves")
		putInCharge(t, leader, "cache", hub)
		writeWorkload(t, leader, "cache", syncedFile(worker))
		c.Eventually(runs(worker, "cache"), worker.Name+" does not run cache")
		c.block(t, leader, spare)
		c.Heal(hub, spare)
		o := c.awaitLeave(t, hub, left)
		if nm, ok := errors.AsType[*join.NotMovedError](o.err); !ok || nm.Words != "cache didn't move" || errors.Is(o.err, daemon.ErrNoLeaderAnswered) {
			t.Fatalf("leaving = %v, want the leader's join.NotMovedError saying %q, as it is", o.err, "cache didn't move")
		}
		c.Advance(oneRound)
		stillRunning(t, hub)
		if s := recordOf(t, leader, hub.Core.ID()).GetState(); s != pb.NodeState_NODE_STATE_APPROVED {
			t.Fatalf("the leader records the node that didn't leave as %v, want APPROVED", s)
		}
		web := fmt.Sprintf("[Homestead]\nNodes=%s\n\n[Container]\nImage=docker.io/library/busybox:1.37\n", hub.Core.ID())
		writeWorkload(t, leader, "web", []byte(web))
		c.Advance(oneRound)
		c.Eventually(runs(hub, "web"), hub.Name+" does not run web, placed on it after its removal was refused")
	})
}

// A node's leave that ends as the charge of its Synced folders moves off
// it, as when its caller goes away, says so: no leader failed to answer.
// The node stays a member.
func TestNodeLeaveCancelledAsItsChargeMoves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, leader, hub, spare, _ := syncedCharge(t)
		c.block(t, leader, leader)
		c.Cut(hub, spare)
		ctx, cancel := context.WithCancel(t.Context())
		left := startLeave(ctx, hub)
		c.Eventually(chargeOn(t, leader, "db", spare), "db's charge does not move off the node that leaves")
		cancel()
		o := c.awaitLeave(t, hub, left)
		if !errors.Is(o.err, context.Canceled) || errors.Is(o.err, daemon.ErrNoLeaderAnswered) {
			t.Fatalf("a leave cancelled as its charge moved = %v, want context.Canceled, and not daemon.ErrNoLeaderAnswered", o.err)
		}
		c.Advance(oneRound)
		stillRunning(t, hub)
		if s := recordOf(t, leader, hub.Core.ID()).GetState(); s != pb.NodeState_NODE_STATE_APPROVED {
			t.Fatalf("the leader records the node whose leave was cancelled as %v, want APPROVED", s)
		}
	})
}

// The last leader-eligible node leaves only with destroyCluster, which
// deletes the cluster with it, asking no one; destroyCluster on any other
// node is an error.
func TestLeaveLastEligibleNeedsDestroyCluster(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, worker), "the worker does not take the first node to lead")

		if _, err := worker.Core.Leave(t.Context(), false, true); !errors.Is(err, daemon.ErrNotLastEligible) || !strings.Contains(err.Error(), "destroyCluster") {
			t.Fatalf("a worker leaving with destroyCluster = %v, want daemon.ErrNotLastEligible, naming destroyCluster", err)
		}
		if _, err := leader.Core.Leave(t.Context(), false, false); !errors.Is(err, daemon.ErrLastEligible) {
			t.Fatalf("the last leader-eligible node leaving = %v, want daemon.ErrLastEligible", err)
		}
		c.Advance(oneRound)
		stillRunning(t, leader)
		stillRunning(t, worker)

		if forced, err := leader.Core.Leave(t.Context(), false, true); err != nil || forced {
			t.Fatalf("the last leader-eligible node leaving with destroyCluster = forced %v, %v; want no error, and not forced", forced, err)
		}
		if err := c.stoppedOnItsOwn(leader); !errors.Is(err, daemon.ErrNodeRemoved) {
			t.Fatalf("the last leader-eligible node, leaving, stopped with %v, want daemon.ErrNodeRemoved", err)
		}
		c.wiped(leader)
	})
}

// A node removed from its cluster finds out from a peer, deletes its
// cluster files, and is uninitialized.
func TestRemovedNodeWipesItself(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, member, worker), "the first node does not lead")

		for _, n := range []*Node{member, worker} {
			if err := leader.Core.RemoveNode(n.Core.ID(), false); err != nil {
				t.Fatal(err)
			}
			c.Advance(oneRound)
			if err := c.stoppedOnItsOwn(n); !errors.Is(err, daemon.ErrNodeRemoved) {
				t.Fatalf("the removed %s stopped with %v, want daemon.ErrNodeRemoved", n.Name, err)
			}
			c.wiped(n)
		}
	})
}

// A node whose clock ran a day ahead writes, as the leader of its side of a
// split, records stamped a day ahead (spec §17 [13]). Once its clock is
// corrected and it reaches a leader-eligible peer, it discards its store,
// logging the kind and ID of each record it loses, takes a copy of the
// peer's, and serves its probation again.
func TestClockAheadNodeDiscardsAndResyncs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		peer := c.Init() // NORMAL, tier 2
		ahead := c.AddMember(pb.Priority_PRIORITY_PREFER, 2)
		both := []*Node{peer, ahead}
		c.Advance(probation + oneRound)
		c.Eventually(leads(ahead, both...), "the PREFER node does not lead")

		c.Partition([]*Node{peer}, []*Node{ahead})
		c.Advance(11 * time.Second)
		c.Eventually(leads(ahead, ahead), "the PREFER node does not lead its side of the split")
		c.SetNodeClock(ahead, 24*time.Hour)
		writeSecret(t, ahead, "system/lost-1", "v")
		writeSecret(t, ahead, "system/lost-2", "v")
		c.SetNodeClock(ahead, 0)

		c.HealAll()
		c.Advance(twoRounds)
		c.Eventually(func() bool { return !holds(t, ahead, secretKey("system/lost-1"))() }, "the node whose clock was ahead does not discard its store")
		for _, name := range []string{"system/lost-1", "system/lost-2"} {
			if !slices.ContainsFunc(ahead.logged(slog.LevelWarn, "discarded a record"), func(l string) bool {
				return strings.Contains(l, "kind="+string(store.KindSecret)) && strings.Contains(l, "id="+name)
			}) {
				t.Errorf("the node whose clock was ahead did not log the kind and ID of %s, which it discarded", name)
			}
			for _, n := range both {
				if holds(t, n, secretKey(name))() {
					t.Errorf("%s holds %s, written while the clock was ahead", n.Name, name)
				}
			}
		}
		c.Eventually(c.storesEqual(both...), "the resynced store differs from its peer's")

		// It serves its probation again before it leads.
		c.Advance(twoRounds)
		c.Eventually(leads(peer, both...), "the peer does not lead while the resynced node serves its probation")
		c.Advance(probation)
		c.Eventually(leads(ahead, both...), "the resynced node does not lead once its probation has passed")
		writeSecret(t, ahead, "system/after", "v")
		c.Eventually(c.storesEqual(both...), "the resynced node's write does not reach its peer")
	})
}

// A node whose clock was ahead, with no peer to copy, keeps its store.
func TestClockAheadNodeAloneKeepsStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		alone := c.Init()
		c.SetNodeClock(alone, 24*time.Hour)
		writeSecret(t, alone, "system/kept-1", "v")
		writeSecret(t, alone, "system/kept-2", "v")
		c.SetNodeClock(alone, 0)

		c.Advance(twoRounds)
		for _, name := range []string{"system/kept-1", "system/kept-2"} {
			if got := opened(t, alone, name); got != "v" {
				t.Errorf("the node alone opens %s to %q, want %q", name, got, "v")
			}
		}
		if got := alone.logged(slog.LevelWarn, "discarded a record"); len(got) != 0 {
			t.Fatalf("the node alone discarded records: %q", got)
		}
		c.Eventually(leads(alone, alone), "the node alone does not lead on")
	})
}
