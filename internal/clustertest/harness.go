// Package clustertest runs several nodes, each a daemon.Core, in one test
// process (spec §17, "Cluster tests"): on a fake clock that the test moves,
// with a clock offset per node, over an in-memory network whose links the
// test can cut.
//
// A Cluster lives in a testing/synctest bubble, which the test starts with
// synctest.Test. That is what keeps the nodes in step with the fake clock:
// after each step of Advance, and before Eventually looks, every node has
// finished all that the step set off (its heartbeats, merges, and streams),
// so a test never waits on real time, and its outcome does not depend on how
// fast the machine is.
package clustertest

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/rank"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// start is the fake clock's time when a Cluster is made.
var start = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

const (
	// eventuallyTimeout is how long Eventually polls, in the bubble's time,
	// which passes only once every node has finished what it can do.
	eventuallyTimeout = 5 * time.Second
	pollInterval      = 10 * time.Millisecond
)

// Cluster is the nodes of one test, their clock, and their network.
type Cluster struct {
	t     *testing.T
	clock *clock.Fake
	net   *network
	log   *testLog
	nodes []*Node
}

// Node is one node of a Cluster. Core is the node's engine, replaced each
// time the node starts.
type Node struct {
	Name string
	Core *daemon.Core

	dir   string
	addr  string
	facts *pb.Facts
	clock *nodeClock
	stop  context.CancelFunc // nil while the node is stopped
	done  chan error         // Run's result
}

// New returns an empty Cluster. t must be a synctest bubble's: New panics
// otherwise. Every node still running when the test ends is stopped.
func New(t *testing.T) *Cluster {
	t.Helper()
	synctest.Wait() // panics outside a bubble, here rather than at the first Advance
	c := &Cluster{t: t, clock: clock.NewFake(start), net: newNetwork(), log: &testLog{t: t}}
	t.Cleanup(func() {
		for _, n := range c.nodes {
			if n.stop != nil {
				if err := c.stop(n); err != nil {
					t.Error(err)
				}
			}
		}
		c.log.close()
	})
	return c
}

// Init starts the first node, made a cluster's first member by Bootstrap: its
// priority is NORMAL, and its tier 2.
func (c *Cluster) Init() *Node {
	c.t.Helper()
	n := c.newNode(2)
	core, err := daemon.NewCore(c.config(n))
	if err != nil {
		c.t.Fatal(err)
	}
	if err := core.Bootstrap(n.Name); err != nil {
		c.t.Fatal(err)
	}
	c.run(n, core)
	return n
}

// AddMember starts a new member, with priority and a machine of tier. The
// leader writes its APPROVED node record and a wrap of the current data key
// for it, and issues its certificates; its store is seeded with the
// cluster's node records, copied from the leader's with their stamps, so
// that it can merge with its peers. Task 14's join replaces this. Until
// then priority must be a ranked one: a worker needs the member list that
// joining brings.
func (c *Cluster) AddMember(priority pb.Priority, tier int) *Node {
	c.t.Helper()
	if _, ranked, err := rank.PriorityValue(priority); err != nil || !ranked {
		c.t.Fatalf("clustertest: AddMember(%v): only a ranked priority, PREFER, NORMAL or AVOID, until joining brings workers (Task 14)", priority)
	}
	leader := c.leader()
	n := c.newNode(tier)
	id, err := nodefiles.NewIdentity(n.Name)
	if err != nil {
		c.t.Fatal(err)
	}
	if err := nodefiles.SaveIdentity(n.dir, id); err != nil {
		c.t.Fatal(err)
	}
	keys, err := id.PublicKeys()
	if err != nil {
		c.t.Fatal(err)
	}
	record, err := proto.Marshal(&pb.NodeRecord{
		Id:            id.ID.String(),
		Name:          id.Name,
		CertPublicKey: keys.Cert,
		WrapPublicKey: keys.Wrap,
		WebPublicKey:  keys.Web,
		State:         pb.NodeState_NODE_STATE_APPROVED,
		Priority:      priority,
		Facts:         n.facts,
	})
	if err != nil {
		c.t.Fatal(err)
	}
	if err := leader.Core.Write(store.Key{Kind: store.KindNode, ID: id.ID.String()}, record, false); err != nil {
		c.t.Fatal(err)
	}
	dk, err := leader.Core.Keyring().Current(leader.Core.Store())
	if err != nil {
		c.t.Fatal(err)
	}
	wrapKey, wrap, err := secrets.WrapRecord(dk, leader.Core.ClusterFingerprint(), id.ID, keys.Wrap)
	if err != nil {
		c.t.Fatal(err)
	}
	if err := leader.Core.Write(wrapKey, wrap, false); err != nil {
		c.t.Fatal(err)
	}
	certs, err := leader.Core.IssueCerts(id.ID, n.Name)
	if err != nil {
		c.t.Fatal(err)
	}
	if err := nodefiles.SaveCerts(n.dir, certs); err != nil {
		c.t.Fatal(err)
	}
	c.seed(n, id, leader)
	c.Start(n)
	return n
}

// seed creates n's store, holding the node records of from's store.
func (c *Cluster) seed(n *Node, id *nodefiles.Identity, from *Node) {
	c.t.Helper()
	nodes, err := from.Core.Store().List(store.KindNode)
	if err != nil {
		c.t.Fatal(err)
	}
	s, err := store.Open(nodefiles.StorePath(n.dir))
	if err != nil {
		c.t.Fatal(err)
	}
	if err := s.ApplyBatch(hlc.New(id.ID, n.clock, hlc.Stamp{}), nodes); err != nil {
		c.t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		c.t.Fatal(err)
	}
}

// leader returns a running node that leads.
func (c *Cluster) leader() *Node {
	c.t.Helper()
	var leader *Node
	c.Eventually(func() bool {
		for _, n := range c.nodes {
			if n.stop != nil && n.Core.IsLeader() {
				leader = n
				return true
			}
		}
		return false
	}, "no node leads")
	return leader
}

// newNode adds a node, not yet started, on a machine of tier.
func (c *Cluster) newNode(tier int) *Node {
	c.t.Helper()
	name := fmt.Sprintf("node%d", len(c.nodes)+1)
	n := &Node{
		Name:  name,
		dir:   c.t.TempDir(),
		addr:  net.JoinHostPort(name+".test", fmt.Sprint(transport.DefaultPort)),
		facts: factsForTier(c.t, tier),
		clock: &nodeClock{fake: c.clock},
	}
	c.nodes = append(c.nodes, n)
	return n
}

// config is n's daemon configuration.
func (c *Cluster) config(n *Node) daemon.Config {
	return daemon.Config{
		DataDir:    n.dir,
		ListenAddr: n.addr,
		Hostname:   n.Name,
		Facts:      n.facts,
		Clock:      n.clock,
		Dialer:     c.net.dialer(n.addr),
		Listen:     c.net.listen,
		GPU:        noGPU{},
		Log:        slog.New(slog.NewTextHandler(c.log, nil)).With("node", n.Name),
	}
}

// Start starts n, stopped, again, from its files.
func (c *Cluster) Start(n *Node) {
	c.t.Helper()
	if n.stop != nil {
		c.t.Fatalf("clustertest: Start(%s): it is running", n.Name)
	}
	core, err := daemon.NewCore(c.config(n))
	if err != nil {
		c.t.Fatal(err)
	}
	c.run(n, core)
}

// run runs core as n, and once n listens, gives n and every other running
// node each other's address.
func (c *Cluster) run(n *Node, core *daemon.Core) {
	c.t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	n.Core, n.stop, n.done = core, stop, make(chan error, 1)
	go func() { n.done <- core.Run(ctx) }()
	synctest.Wait()
	select {
	case err := <-n.done:
		n.stop = nil
		c.t.Fatalf("clustertest: %s stopped as it started: %v", n.Name, err)
	default:
	}
	for _, m := range c.nodes {
		if m != n && m.stop != nil {
			c.hint(n, m)
			c.hint(m, n)
		}
	}
	synctest.Wait()
}

// hint tells a's table where b is.
func (c *Cluster) hint(a, b *Node) {
	c.t.Helper()
	if err := a.Core.Table().Hint(membership.PeerAddr{ID: b.Core.ID(), Addr: b.addr}); err != nil {
		c.t.Fatal(err)
	}
}

// Stop stops n and closes its store. Its files stay, for Start.
func (c *Cluster) Stop(n *Node) {
	c.t.Helper()
	if n.stop == nil {
		c.t.Fatalf("clustertest: Stop(%s): it is not running", n.Name)
	}
	if err := c.stop(n); err != nil {
		c.t.Fatal(err)
	}
}

func (c *Cluster) stop(n *Node) error {
	n.stop()
	n.stop = nil
	if err := <-n.done; err != nil {
		return fmt.Errorf("clustertest: %s stopped with an error: %w", n.Name, err)
	}
	return n.Core.Close()
}

// Cut cuts the link between a and b: their connections close, and neither
// can reach the other until the link is healed.
func (c *Cluster) Cut(a, b *Node) {
	c.t.Helper()
	if err := c.net.setCut(a.addr, b.addr, true); err != nil {
		c.t.Fatal(err)
	}
	synctest.Wait()
}

// Heal heals the link between a and b.
func (c *Cluster) Heal(a, b *Node) {
	c.t.Helper()
	if err := c.net.setCut(a.addr, b.addr, false); err != nil {
		c.t.Fatal(err)
	}
}

// Partition cuts every link between nodes of different groups.
func (c *Cluster) Partition(groups ...[]*Node) {
	c.t.Helper()
	for i, g := range groups {
		for _, h := range groups[i+1:] {
			for _, a := range g {
				for _, b := range h {
					c.Cut(a, b)
				}
			}
		}
	}
}

// HealAll heals every link.
func (c *Cluster) HealAll() { c.net.healAll() }

// Advance moves the fake clock forward by d, one second at a time. After each
// step, every node finishes all that the step set off before the next.
func (c *Cluster) Advance(d time.Duration) {
	for d > 0 {
		step := min(d, time.Second)
		c.clock.Advance(step)
		d -= step
		synctest.Wait()
	}
}

// SetNodeClock sets how far n's clock is from the cluster's: n's wall time is
// the fake clock's plus offset. Its timers still follow the fake clock.
func (c *Cluster) SetNodeClock(n *Node, offset time.Duration) {
	n.clock.offset.Store(int64(offset))
}

// Eventually fails the test with msg unless cond holds within
// eventuallyTimeout. It first lets every node finish what it can do, and
// looks again each pollInterval of the bubble's time.
func (c *Cluster) Eventually(cond func() bool, msg string) {
	c.t.Helper()
	for waited := time.Duration(0); ; waited += pollInterval {
		synctest.Wait()
		if cond() {
			return
		}
		if waited >= eventuallyTimeout {
			c.t.Fatal(msg)
		}
		time.Sleep(pollInterval)
	}
}

// StoresEqual reports whether every one of nodes holds the same records, with
// the same stamps.
func (c *Cluster) StoresEqual(nodes ...*Node) bool {
	c.t.Helper()
	var first []store.DigestEntry
	for i, n := range nodes {
		digest, err := n.Core.Store().Digest()
		if err != nil {
			c.t.Fatalf("clustertest: %s's store: %v", n.Name, err)
		}
		if i == 0 {
			first = digest
		} else if !slices.Equal(first, digest) {
			return false
		}
	}
	return true
}

// tierFacts are the facts of a machine of each capability tier.
var tierFacts = map[int]*pb.Facts{
	1: {Cores: 8, MemBytes: 16 << 30, Wired: true},
	2: {Cores: 4, MemBytes: 4 << 30},
	3: {Cores: 2, MemBytes: 2 << 30},
	4: {Cores: 8, MemBytes: 16 << 30, Battery: true},
}

// factsForTier returns the facts of a machine that rank.Tier puts in tier.
func factsForTier(t *testing.T, tier int) *pb.Facts {
	t.Helper()
	facts, ok := tierFacts[tier]
	if !ok {
		t.Fatalf("clustertest: no machine of tier %d; tiers are 1 to 4", tier)
	}
	got := rank.Tier(rank.TierInput{Cores: int(facts.GetCores()), MemBytes: facts.GetMemBytes(), Battery: facts.GetBattery(), Wired: facts.GetWired()})
	if got != tier {
		t.Fatalf("clustertest: the facts for tier %d are of tier %d", tier, got)
	}
	return proto.Clone(facts).(*pb.Facts)
}

// nodeClock is one node's clock: the cluster's fake clock, offset by a
// duration that SetNodeClock sets, for the wall time only.
type nodeClock struct {
	fake   *clock.Fake
	offset atomic.Int64 // time.Duration
}

func (c *nodeClock) Now() time.Time                         { return c.fake.Now().Add(time.Duration(c.offset.Load())) }
func (c *nodeClock) NewTicker(d time.Duration) clock.Ticker { return c.fake.NewTicker(d) }
func (c *nodeClock) After(d time.Duration) <-chan time.Time { return c.fake.After(d) }

// noGPU is a machine with no GPU.
type noGPU struct{}

func (noGPU) Read(context.Context) (nodeinfo.GPUUsage, error) { return nodeinfo.GPUUsage{}, nil }

// testLog passes the nodes' logs to the test log until the cluster has been
// cleaned up. Lines that arrive later, from goroutines that the bubble is
// still winding down, are dropped: logging after a test ends panics.
type testLog struct {
	t *testing.T

	mu     sync.Mutex
	closed bool
}

func (l *testLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed {
		l.t.Log(strings.TrimSuffix(string(p), "\n"))
	}
	return len(p), nil
}

func (l *testLog) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
}
