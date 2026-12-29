package clustertest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// probation is the default probation period, which these tests leave as it is.
const probation = 60 * time.Second

// A node learns what a peer says of itself, such as whether it is eligible,
// only from the peer's heartbeats, one every membership.Interval. So after an
// event, a test that asks every node who leads first lets heartbeats carry
// the news:
//   - after a node starts, one round: the node and its peers exchanged
//     heartbeats as it started, and merged, and the next round carries what
//     each then says of itself;
//   - after a link comes back, two rounds: the first reconnects the nodes and
//     sets off their merges, the second carries what follows from them.
const (
	oneRound  = membership.Interval
	twoRounds = 2 * membership.Interval
)

// leads returns a condition that holds when every one of nodes takes want to
// be the leader.
func leads(want *Node, nodes ...*Node) func() bool {
	return func() bool {
		for _, n := range nodes {
			if id, ok := n.Core.Leader(); !ok || id != want.Core.ID() {
				return false
			}
		}
		return true
	}
}

// storesEqual returns StoresEqual of nodes as a condition.
func (c *Cluster) storesEqual(nodes ...*Node) func() bool {
	return func() bool { return c.StoresEqual(nodes...) }
}

// knowsAt reports whether n's table knows peer at peer's address.
func knowsAt(n, peer *Node) bool {
	return slices.Contains(n.Core.Table().KnownAddrs(), membership.PeerAddr{ID: peer.Core.ID(), Addr: peer.addr})
}

// hears reports whether n has heard from peer within membership.DownAfter.
func hears(n, peer *Node) bool {
	return slices.ContainsFunc(n.Core.Table().Connected(), func(p membership.Peer) bool { return p.From == peer.Core.ID() })
}

// The records these tests write, where any record would do, are secrets of
// the cluster's own, whose names are under system/, sealed with the
// cluster's current data key: those alone hold their values in their
// records.

func secretKey(name string) store.Key { return store.Key{Kind: store.KindSecret, ID: name} }

// currentKey returns the current data key as n holds it.
func currentKey(t *testing.T, n *Node) secrets.DataKey {
	t.Helper()
	var dk secrets.DataKey
	err := n.Core.WithStore(func(s *store.Store, kr *secrets.Keyring) error {
		var err error
		dk, err = kr.Current(s)
		return err
	})
	if err != nil {
		t.Fatalf("%s holds no current data key: %v", n.Name, err)
	}
	return dk
}

// openSecret opens the secret name in n's store.
func openSecret(n *Node, name string) ([]byte, error) {
	var value []byte
	err := n.Core.WithStore(func(s *store.Store, kr *secrets.Keyring) error {
		var err error
		value, err = kr.OpenSecret(s, name)
		return err
	})
	return value, err
}

// sealed returns the record of the secret name holding value, sealed with
// the current data key as n holds it.
func sealed(t *testing.T, n *Node, name, value string) (store.Key, []byte) {
	t.Helper()
	k, rec, err := secrets.SealRecord(currentKey(t, n), name, []byte(value))
	if err != nil {
		t.Fatal(err)
	}
	return k, rec
}

// writeSecret writes the secret name = value through n, which must lead.
func writeSecret(t *testing.T, n *Node, name, value string) {
	t.Helper()
	k, rec := sealed(t, n, name, value)
	if err := n.Core.Write(k, rec); err != nil {
		t.Fatalf("write %s on %s: %v", name, n.Name, err)
	}
}

// writeSetting writes the setting name = value through n, which must lead.
func writeSetting(t *testing.T, n *Node, name, value string) {
	t.Helper()
	b, err := proto.Marshal(&pb.SettingRecord{Name: name, Value: value})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Core.Write(store.Key{Kind: store.KindSetting, ID: name}, b); err != nil {
		t.Fatalf("write %s on %s: %v", name, n.Name, err)
	}
}

// writeWorkload writes the workload record of the container name, whose file
// is file, through n, which must lead.
func writeWorkload(t *testing.T, n *Node, name string, file []byte) {
	t.Helper()
	b, err := proto.Marshal(&pb.WorkloadRecord{Kind: records.WorkloadKindContainer, File: file, Created: timestamppb.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Core.Write(store.Key{Kind: store.KindWorkload, ID: name}, b); err != nil {
		t.Fatalf("write %s on %s: %v", name, n.Name, err)
	}
}

// updateNode has leader, which must lead, change its record of n, as change
// says, with daemon.Core.UpdateNode.
func updateNode(t *testing.T, leader, n *Node, change func(rec *pb.NodeRecord)) {
	t.Helper()
	err := leader.Core.UpdateNode(n.Core.ID(), func(rec *pb.NodeRecord) (*pb.NodeRecord, error) {
		if rec == nil {
			return nil, fmt.Errorf("%s holds no record of %s", leader.Name, n.Name)
		}
		change(rec)
		return rec, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// held returns the record at k in n's store.
func held(t *testing.T, n *Node, k store.Key) store.Record {
	t.Helper()
	r, ok, err := n.Core.Store().Get(k)
	if err != nil || !ok {
		t.Fatalf("%s's store holds no %s/%s: %v", n.Name, k.Kind, k.ID, err)
	}
	return r
}

// holds returns a condition that holds when n's store holds a record at k.
func holds(t *testing.T, n *Node, k store.Key) func() bool {
	return func() bool {
		_, ok, err := n.Core.Store().Get(k)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
}

// opened returns the value of the secret name in n's store.
func opened(t *testing.T, n *Node, name string) string {
	t.Helper()
	v, err := openSecret(n, name)
	if err != nil {
		t.Fatalf("%s cannot open the secret %s: %v", n.Name, name, err)
	}
	return string(v)
}

// skewed returns a condition that holds when n's table marks peer skewed.
func skewed(n, peer *Node) func() bool {
	return func() bool {
		p, ok := n.Core.Table().Peer(peer.Core.ID())
		return ok && p.Skewed
	}
}

func TestThreeNodesLowestRankLeads(t *testing.T) { // spec §17 [1]
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		first := c.Init() // NORMAL, tier 2
		best := c.AddMember(pb.Priority_PRIORITY_NORMAL, 1)
		other := c.AddMember(pb.Priority_PRIORITY_AVOID, 1)
		all := []*Node{first, best, other}

		c.Advance(oneRound)
		c.Eventually(leads(first, all...), "the first node does not lead while the others serve their probation")
		c.Advance(probation)
		c.Eventually(leads(best, all...), "NORMAL at tier 1 does not lead NORMAL at tier 2 and AVOID at tier 1")
	})
}

func TestLeaderStopsAnotherTakesOverSameState(t *testing.T) { // spec §17 [2]
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		next := c.Init() // NORMAL, tier 2
		leader := c.AddMember(pb.Priority_PRIORITY_PREFER, 2)
		last := c.AddMember(pb.Priority_PRIORITY_AVOID, 2)
		all := []*Node{next, leader, last}
		c.Advance(probation + oneRound)
		c.Eventually(leads(leader, all...), "the PREFER node does not lead")

		for i := range 10 {
			writeSecret(t, leader, fmt.Sprintf("system/secret-%d", i), "v")
		}
		c.Eventually(c.storesEqual(all...), "the followers do not hold the leader's ten secrets")

		c.Stop(leader)
		c.Advance(11 * time.Second)
		survivors := []*Node{next, last}
		c.Eventually(leads(next, survivors...), "the next-lowest rank does not take over")
		if !c.StoresEqual(survivors...) {
			t.Fatal("the survivors' stores differ")
		}
		for i := range 10 {
			held(t, next, secretKey(fmt.Sprintf("system/secret-%d", i)))
		}
		// The other survivor follows the new leader once its follow of
		// the stopped one has failed, and been paced to the next interval.
		c.Advance(oneRound)
		writeSecret(t, next, "system/after", "v")
		c.Eventually(c.storesEqual(survivors...), "the new leader's write does not reach the other survivor")
	})
}

func TestBetterNodeTakesOverOnlyAfterProbation(t *testing.T) { // spec §17 [3]
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		old := c.Init() // NORMAL, tier 2
		better := c.AddMember(pb.Priority_PRIORITY_PREFER, 2)
		both := []*Node{old, better}
		c.Advance(oneRound)
		c.Eventually(leads(old, both...), "the first node does not lead once the better node connects")

		c.Advance(probation - oneRound - time.Second) // 59s after the better node started
		c.Eventually(leads(old, both...), "the first node does not lead 59s after the better node started")
		if better.Core.IsLeader() {
			t.Fatal("the better node leads before its probation has passed")
		}
		c.Advance(2 * time.Second)
		c.Eventually(leads(better, both...), "the better node does not lead 61s after it started")
	})
}

func TestSplitTwoLeadersThenConverge(t *testing.T) { // spec §17 [4]
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		a := c.Init() // NORMAL, tier 2
		b := c.AddMember(pb.Priority_PRIORITY_PREFER, 2)
		d := c.AddMember(pb.Priority_PRIORITY_AVOID, 2)
		all := []*Node{a, b, d}
		c.Advance(probation + oneRound)
		c.Eventually(leads(b, all...), "the PREFER node does not lead")

		c.Partition([]*Node{b}, []*Node{a, d})
		c.Advance(11 * time.Second)
		c.Eventually(leads(b, b), "the PREFER node does not lead its side of the split")
		c.Eventually(leads(a, a, d), "the NORMAL node does not lead its side of the split")

		writeSecret(t, b, "system/a", "written on b's side")
		writeSecret(t, b, "system/only-b", "b")
		c.Advance(time.Second)
		writeSecret(t, a, "system/a", "written on a's side")
		writeSecret(t, a, "system/only-a", "a")
		winner := held(t, a, secretKey("system/a")) // the later write's
		if onB := held(t, b, secretKey("system/a")); onB.Stamp.Compare(winner.Stamp) >= 0 {
			t.Fatalf("a's write of a, 1s after b's, is stamped %+v, not after b's %+v", winner.Stamp, onB.Stamp)
		}

		c.HealAll()
		c.Advance(twoRounds)
		c.Eventually(c.storesEqual(all...), "the stores differ after the split heals")
		c.Eventually(leads(b, all...), "the PREFER node does not lead after the split heals")
		for _, n := range all {
			if got := held(t, n, secretKey("system/a")); got.Stamp != winner.Stamp {
				t.Errorf("%s holds the version of a stamped %+v, want the later stamp's, %+v", n.Name, got.Stamp, winner.Stamp)
			}
			if got := opened(t, n, "system/a"); got != "written on a's side" {
				t.Errorf("%s holds a = %q, want the later write's, %q", n.Name, got, "written on a's side")
			}
			held(t, n, secretKey("system/only-a"))
			held(t, n, secretKey("system/only-b"))
		}
	})
}

func TestFutureStampRefusedAndPeerSkewed(t *testing.T) { // spec §17 [8]
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		ahead := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		other := c.AddMember(pb.Priority_PRIORITY_AVOID, 3)
		c.Eventually(c.storesEqual(leader, ahead, other), "the members do not merge with the first node")

		// Cut the node off, so that its peers meet the record only when they
		// reconnect and merge.
		c.Cut(ahead, leader)
		c.Cut(ahead, other)
		c.Advance(11 * time.Second)
		future := c.clock.Now().Add(hlc.MaxDrift + time.Minute)
		stamper := hlc.New(ahead.Core.ID(), clock.NewFake(future), hlc.Stamp{})
		k, rec := sealed(t, ahead, "system/from-the-future", "f")
		injected, err := ahead.Core.Store().Put(stamper, k, rec, false)
		if err != nil {
			t.Fatal(err)
		}

		c.HealAll()
		c.Advance(oneRound)
		for _, peer := range []*Node{leader, other} {
			c.Eventually(skewed(peer, ahead), fmt.Sprintf("%s does not mark the node that sent a future stamp skewed", peer.Name))
			if _, ok, err := peer.Core.Store().Get(injected.Key); err != nil || ok {
				t.Errorf("%s's store holds the record stamped in the future (%v, %v)", peer.Name, ok, err)
			}
		}
	})
}

// A leader that streams a record stamped too far ahead is marked skewed by
// its followers, which refuse the record. [8] meets the stamp in a merge; this
// test meets it in the live stream.
func TestFollowerMarksALeaderThatStreamsAFutureStampSkewed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		followers := []*Node{c.AddMember(pb.Priority_PRIORITY_NORMAL, 3), c.AddMember(pb.Priority_PRIORITY_AVOID, 3)}
		c.Advance(oneRound)
		c.Eventually(leads(leader, append(followers, leader)...), "the first node does not lead")
		c.Eventually(c.storesEqual(append(followers, leader)...), "the members do not merge with the first node")

		future := c.clock.Now().Add(hlc.MaxDrift + time.Minute)
		stamper := hlc.New(leader.Core.ID(), clock.NewFake(future), hlc.Stamp{})
		k, rec := sealed(t, leader, "system/from-the-future", "f")
		injected, err := leader.Core.Store().Put(stamper, k, rec, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range followers {
			c.Eventually(skewed(f, leader), fmt.Sprintf("%s does not mark the leader that streamed a future stamp skewed", f.Name))
			if _, ok, err := f.Core.Store().Get(injected.Key); err != nil || ok {
				t.Errorf("%s's store holds the record stamped in the future (%v, %v)", f.Name, ok, err)
			}
		}
	})
}

func TestSkewedNodeDoesNotBlockLeaderElection(t *testing.T) { // spec §17 [12]
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		off := c.Init() // NORMAL, tier 2
		best := c.AddMember(pb.Priority_PRIORITY_NORMAL, 1)
		other := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		all := []*Node{off, best, other}
		c.Eventually(c.storesEqual(all...), "the members do not merge with the first node")

		c.SetNodeClock(off, 20*time.Minute)
		c.Advance(probation + 11*time.Second)
		c.Eventually(leads(best, best, other), "the two nodes whose clocks agree do not elect a leader")
		for _, n := range []*Node{best, other} {
			c.Eventually(skewed(n, off), fmt.Sprintf("%s does not mark the node whose clock is 20 minutes ahead skewed", n.Name))
			c.Eventually(skewed(off, n), fmt.Sprintf("the node whose clock is 20 minutes ahead does not mark %s skewed", n.Name))
		}
		writeSecret(t, best, "system/while-skewed", "v")
		c.Eventually(holds(t, other, secretKey("system/while-skewed")), "the leader's write does not reach its follower")

		c.SetNodeClock(off, 0)
		c.Advance(twoRounds)
		c.Eventually(c.storesEqual(all...), "the stores differ once the clock is corrected")
		c.Eventually(leads(best, all...), "the best node does not lead all three once the clock is corrected")
	})
}

// skewedPair is the membership.SkewedPair of nodes m and n.
func skewedPair(m, n *Node) membership.SkewedPair {
	p := membership.SkewedPair{A: m.Core.ID(), B: n.Core.ID()}
	if bytes.Compare(p.B[:], p.A[:]) < 0 {
		p.A, p.B = p.B, p.A
	}
	return p
}

// skewedPairsAre returns a condition that holds when n knows of exactly the
// skewed pairs want.
func skewedPairsAre(n *Node, want ...membership.SkewedPair) func() bool {
	return func() bool { return slices.Equal(n.Core.Table().SkewedPairs(), want) }
}

// Every node knows every skewed pair, not only its own (spec §12,
// "Visibility"): with x's and y's clocks 12 minutes apart, and each 6 minutes
// from first's, first is skewed against neither, and knows the pair x–y from
// their heartbeats. Once their clocks agree, the pair goes.
func TestEveryNodeKnowsEverySkewedPair(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		first := c.Init()
		x := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		y := c.AddMember(pb.Priority_PRIORITY_NEVER, 3)
		c.Advance(oneRound)

		c.SetNodeClock(first, 6*time.Minute)
		c.SetNodeClock(y, 12*time.Minute)
		c.Advance(twoRounds)
		c.Eventually(skewedPairsAre(first, skewedPair(x, y)), "the first node does not know the pair x–y, skewed against each other")
		for _, n := range []*Node{x, y} {
			if skewed(first, n)() {
				t.Fatalf("the first node is skewed against %s, whose clock is 6 minutes from its own", n.Name)
			}
		}

		c.SetNodeClock(y, 6*time.Minute)
		c.Advance(twoRounds)
		c.Eventually(skewedPairsAre(first), "the pair x–y stays once their clocks agree")
	})
}

// The probation period set in the store holds on a node that learns it by
// replication, not only on the node that wrote it.
func TestProbationSettingTakesEffect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const shorter = 10 * time.Second
		c := New(t)
		old := c.Init() // NORMAL, tier 2
		writeSetting(t, old, records.SettingProbationSeconds, fmt.Sprint(int(shorter.Seconds())))
		better := c.AddMember(pb.Priority_PRIORITY_PREFER, 2)
		both := []*Node{old, better}
		c.Advance(oneRound)
		c.Eventually(leads(old, both...), "the first node does not lead while the better node serves its probation")

		c.Advance(shorter)
		c.Eventually(leads(better, both...), "the better node does not lead once the probation set in the store has passed")
	})
}

func TestWriteWithoutLeaderFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		first := c.Init()
		all := []*Node{first, c.AddMember(pb.Priority_PRIORITY_NORMAL, 2), c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)}
		c.Eventually(c.storesEqual(all...), "the members do not merge with the first node")

		// A restart ends init's exemption: every node now serves its probation.
		c.Stop(first)
		c.Start(first)
		c.Advance(probation / 2)
		c.Eventually(func() bool {
			for _, n := range all {
				if len(n.Core.Table().StorePeers()) != len(all)-1 {
					return false
				}
			}
			return true
		}, "the three nodes do not reconnect")
		for _, n := range all {
			k, rec := sealed(t, n, "system/refused", "v")
			err := n.Core.Write(k, rec)
			if !errors.Is(err, daemon.ErrNoLeader) || !strings.Contains(err.Error(), "no leader") {
				t.Errorf("Write on %s = %v, want an error saying there is no leader", n.Name, err)
			}
		}
	})
}

func TestWriteOnFollowerFailsNamingTheLeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		follower := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, follower), "the first node does not lead")

		k, rec := sealed(t, follower, "system/refused", "v")
		err := follower.Core.Write(k, rec)
		if !errors.Is(err, daemon.ErrNotLeader) || !strings.Contains(err.Error(), "not leader") || !strings.Contains(err.Error(), leader.Core.ID().String()) {
			t.Fatalf("Write on a follower = %v, want an error saying it is not leader and naming %s", err, leader.Core.ID())
		}
		if err := follower.Core.Delete(k); !errors.Is(err, daemon.ErrNotLeader) {
			t.Fatalf("Delete on a follower = %v, want ErrNotLeader", err)
		}
	})
}

// A node record that changes in the store changes who leads at once, with no
// heartbeat: the clock stands still from the write until every node agrees.
func TestPriorityChangeMovesLeadershipWithoutHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init() // NORMAL, tier 2
		promoted := c.AddMember(pb.Priority_PRIORITY_AVOID, 2)
		other := c.AddMember(pb.Priority_PRIORITY_AVOID, 3)
		all := []*Node{leader, promoted, other}
		c.Advance(probation + oneRound)
		c.Eventually(leads(leader, all...), "the NORMAL node does not lead the two AVOID nodes")
		c.Eventually(c.storesEqual(all...), "the stores differ")

		updateNode(t, leader, promoted, func(rec *pb.NodeRecord) { rec.Priority = pb.Priority_PRIORITY_PREFER })
		if id, ok := leader.Core.Leader(); !ok || id != promoted.Core.ID() {
			t.Fatalf("right after the write, the writer takes %v (%v) to lead, want %s", id, ok, promoted.Name)
		}
		c.Eventually(leads(promoted, all...), "the node made PREFER does not lead on every node")

		// A node that asked the new leader for its stream before the new
		// leader knew that it leads asks again at the next interval.
		c.Advance(oneRound)
		writeSecret(t, promoted, "system/after", "v")
		c.Eventually(c.storesEqual(all...), "the others do not follow the new leader")
	})
}

func TestLeaderClientReachesTheLeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		follower := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, follower), "the first node does not lead")
		if _, _, ok := leader.Core.LeaderClient(); ok {
			t.Error("the leader has a client aimed at the leader, itself")
		}

		httpClient, baseURL, ok := follower.Core.LeaderClient()
		if !ok {
			t.Fatal("the follower has no client aimed at the leader")
		}
		var answeredBy []uuid.UUID // the node of each response's certificate
		next := httpClient.Transport
		httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp, err := next.RoundTrip(r)
			if err == nil {
				id, err := ca.PeerID(resp.TLS.PeerCertificates[0])
				if err != nil {
					t.Error(err)
				}
				answeredBy = append(answeredBy, id)
			}
			return resp, err
		})
		peers := pbconnect.NewPeerServiceClient(connect.NewClient(connecthttp.NewTransport(httpClient, baseURL)))
		res, err := peers.Merge(t.Context(), &pb.MergeRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if want := []uuid.UUID{leader.Core.ID()}; !slices.Equal(answeredBy, want) {
			t.Fatalf("the leader client's call was answered by %v, want the leader, %v", answeredBy, want)
		}
		digest, err := leader.Core.Store().Digest()
		if err != nil {
			t.Fatal(err)
		}
		if len(res.GetDigest()) != len(digest) {
			t.Fatalf("the leader client's call was answered with a digest of %d records, want the leader's %d", len(res.GetDigest()), len(digest))
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// After a power cut, every node starts again at once, and each knows its
// peers only from peers.json: the cluster forms again, with one leader.
func TestClusterFormsAgainAfterEveryNodeRestarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		first := c.Init()
		second := c.AddMember(pb.Priority_PRIORITY_NORMAL, 2)
		third := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		all := []*Node{first, second, third}
		c.Advance(oneRound)
		c.Eventually(leads(first, all...), "the first node does not lead")

		for _, n := range all {
			c.Stop(n)
		}
		for _, n := range all {
			c.Start(n)
		}
		c.Advance(probation + oneRound)
		leader := c.leader()
		c.Eventually(leads(leader, all...), "the nodes do not agree on a leader after they all restart")
		writeSetting(t, leader, records.SettingProbationSeconds, "30")
		c.Eventually(c.storesEqual(first, second), "a write on the leader does not reach the other store")
	})
}

// A node whose first usage sample takes its time, as a GPU's may, serves its
// port from as soon as it listens, but its heartbeats carry the sample: a
// peer's heartbeat waits for it, with nothing failing meanwhile, and the
// node, once it has it, is a connected member again.
func TestHeartbeatsWaitForTheFirstUsageSample(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		a := c.Init()
		b := c.AddMember(pb.Priority_PRIORITY_NORMAL, 2)
		c.Advance(twoRounds)
		c.Eventually(connected(a, b), "the nodes are not connected")

		c.Stop(b)
		gpu := gatedGPU{open: make(chan struct{})}
		b.gpu = gpu
		c.Start(b)
		c.Advance(5 * membership.Interval)
		if panics := b.logged(slog.LevelWarn, "panic"); len(panics) != 0 {
			t.Errorf("%s, with no usage sample yet, logged %q", b.Name, panics)
		}
		close(gpu.open)
		c.Advance(twoRounds)
		c.Eventually(connected(a, b), "the restarted node is not connected once it has its first usage sample")
	})
}

// gatedGPU is a machine whose GPU reads wait until open is closed, or their
// context ends: a usage sample that takes its time.
type gatedGPU struct{ open chan struct{} }

func (g gatedGPU) Read(ctx context.Context) (nodeinfo.GPUReading, error) {
	select {
	case <-g.open:
		return nodeinfo.GPUReading{}, nil
	case <-ctx.Done():
		return nodeinfo.GPUReading{}, ctx.Err()
	}
}
