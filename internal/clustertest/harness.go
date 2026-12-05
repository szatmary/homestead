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

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/rank"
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
	nodes []*Node
}

// Node is one node of a Cluster. Core is the node's engine, replaced each
// time the node starts.
type Node struct {
	Name string
	Core *daemon.Core

	// hostname is the machine's hostname, which the node's certificates
	// name: its Name, unless the test renames the machine while the node
	// is stopped.
	hostname string
	dir      string
	addr     string
	facts    *pb.Facts
	gpu      nodeinfo.GPUSource // the machine's GPU: none, unless the test gives it one
	clock    *nodeClock
	log      *nodeLog
	stop     context.CancelFunc // nil while the node is stopped
	done     chan error         // Run's result
	ran      bool               // the node has run before
}

// New returns an empty Cluster. t must be a synctest bubble's: New panics
// otherwise. Every node still running when the test ends is stopped.
func New(t *testing.T) *Cluster {
	t.Helper()
	synctest.Wait() // panics outside a bubble, here rather than at the first Advance
	c := &Cluster{t: t, clock: clock.NewFake(start), net: newNetwork()}
	t.Cleanup(func() {
		for _, n := range c.nodes {
			if n.stop != nil {
				if err := c.stop(n); err != nil {
					t.Error(err)
				}
			}
		}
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

// AddMember starts a new member, with priority and a machine of tier. It
// joins through the leader, as a machine does (join.Join), and the leader
// approves it with priority. A ranked member's store starts with the
// cluster's node records, which the approval delivers; the leader's
// housekeeping then writes its wrap of the data key (spec §8), which reaches
// it by replication. A worker, whose priority is NEVER, holds no store: it
// starts with the member list the approval delivers (members.json).
func (c *Cluster) AddMember(priority pb.Priority, tier int) *Node {
	c.t.Helper()
	n := c.newNode(tier)
	c.admit(n, priority)
	return n
}

// admit joins n, a node that is not running and holds no identity, new or
// wiped, through the leader, which approves it with priority, and starts it,
// as AddMember describes.
func (c *Cluster) admit(n *Node, priority pb.Priority) {
	c.t.Helper()
	if _, _, err := rank.PriorityValue(priority); err != nil {
		c.t.Fatalf("clustertest: admit %s at %v: %v", n.Name, priority, err)
	}
	leader := c.leader()
	progress, id := c.join(c.t.Context(), n, leader.addr)
	if p := c.nextProgress(progress); p.State != pb.JoinState_JOIN_STATE_PENDING || p.Err != nil {
		c.t.Fatalf("clustertest: admit: %s reports %v, %v; want it PENDING", n.Name, p.State, p.Err)
	}
	if err := leader.Core.Joins().Approve(id, priority); err != nil {
		c.t.Fatal(err)
	}
	if p := c.nextProgress(progress); p.State != pb.JoinState_JOIN_STATE_APPROVED || p.Err != nil {
		c.t.Fatalf("clustertest: admit: %s reports %v, %v; want it APPROVED", n.Name, p.State, p.Err)
	}
	c.startJoined(n, leader)
}

// startJoined starts n, a node just approved through via, knowing only via's
// address, as the daemon's join leaves it (daemon's joining.go). Every other
// address it, and its peers, learn from heartbeats.
func (c *Cluster) startJoined(n, via *Node) {
	c.t.Helper()
	c.Start(n)
	c.hint(n, via)
	synctest.Wait()
}

// join starts joining n, a new node that is not running, to the cluster
// through the member at addr, until ctx ends. It returns the join's progress,
// and the ID of the identity the join made for n.
func (c *Cluster) join(ctx context.Context, n *Node, addr string) (<-chan join.Progress, uuid.UUID) {
	c.t.Helper()
	progress, err := join.Join(ctx, join.Config{
		Dir:      n.dir,
		Name:     n.Name,
		Hostname: n.hostname,
		Addr:     addr,
		Facts:    n.facts,
		Dialer:   c.net.dialer(n.addr),
		Clock:    n.clock,
		Log:      n.logger(),
	})
	if err != nil {
		c.t.Fatal(err)
	}
	id, err := nodefiles.LoadIdentity(n.dir)
	if err != nil {
		c.t.Fatal(err)
	}
	return progress, id.ID
}

// nextProgress returns the next progress of a join, once every node has
// done what it can, within eventuallyTimeout. A join that ends without one
// fails the test.
func (c *Cluster) nextProgress(progress <-chan join.Progress) join.Progress {
	c.t.Helper()
	var p join.Progress
	open := false
	c.Eventually(func() bool {
		select {
		case p, open = <-progress:
			return true
		default:
			return false
		}
	}, "the joining node reports no progress")
	if !open {
		c.t.Fatal("clustertest: the join ended without another progress report")
	}
	return p
}

// joinEnded returns a condition that holds once a join's progress has ended.
// No report may come before that.
func (c *Cluster) joinEnded(progress <-chan join.Progress) func() bool {
	return func() bool {
		select {
		case p, open := <-progress:
			if open {
				c.t.Fatalf("clustertest: the join reports %v, %v after its outcome", p.State, p.Err)
			}
			return true
		default:
			return false
		}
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
		Name:     name,
		hostname: name,
		dir:      c.t.TempDir(),
		addr:     net.JoinHostPort(name+".test", fmt.Sprint(transport.DefaultPort)),
		facts:    factsForTier(c.t, tier),
		gpu:      noGPU{},
		clock:    &nodeClock{fake: c.clock},
		log:      &nodeLog{t: c.t},
	}
	c.nodes = append(c.nodes, n)
	return n
}

// config is n's daemon configuration.
func (c *Cluster) config(n *Node) daemon.Config {
	return daemon.Config{
		DataDir:    n.dir,
		ListenAddr: n.addr,
		Hostname:   n.hostname,
		Facts:      n.facts,
		Clock:      n.clock,
		Dialer:     c.net.dialer(n.addr),
		Listen:     c.net.listen,
		GPU:        n.gpu,
		Log:        n.logger(),
	}
}

// logger is the logger of n, which writes to n.log, and calls n's hooks
// (onLogged).
func (n *Node) logger() *slog.Logger {
	return slog.New(hookHandler{Handler: slog.NewTextHandler(n.log, nil), log: n.log}).With("node", n.Name)
}

// hookHandler writes each line with Handler, and then calls the hooks of log
// that the line's message is due (onLogged), with no lock of Handler's held:
// the text handler writes under a lock, which a hook that blocks would hold,
// and stop every other line of the node.
type hookHandler struct {
	slog.Handler
	log *nodeLog
}

func (h hookHandler) Handle(ctx context.Context, r slog.Record) error {
	err := h.Handler.Handle(ctx, r)
	h.log.callHooks(r.Message)
	return err
}

func (h hookHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return hookHandler{Handler: h.Handler.WithAttrs(attrs), log: h.log}
}

func (h hookHandler) WithGroup(name string) slog.Handler {
	return hookHandler{Handler: h.Handler.WithGroup(name), log: h.log}
}

// Start starts n, stopped, again, from its files.
func (c *Cluster) Start(n *Node) {
	c.t.Helper()
	if n.stop != nil {
		c.t.Fatalf("clustertest: Start(%s): it is running", n.Name)
	}
	restart := n.ran
	core, err := daemon.NewCore(c.config(n))
	if err != nil {
		c.t.Fatal(err)
	}
	c.run(n, core)
	if !restart {
		return
	}
	// A ranked node keeps no peer's address across a restart yet, so nodes
	// that all restart at once could never find each other. Until each
	// member caches the addresses it knows, a restarted node and every
	// running node are given each other's address here.
	for _, m := range c.nodes {
		if m != n && m.stop != nil {
			c.hint(n, m)
			c.hint(m, n)
		}
	}
	synctest.Wait()
}

// run runs core as n, until it is stopped.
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
	n.ran = true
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

// stoppedOnItsOwn waits, within eventuallyTimeout, for n to stop of its own
// accord, closes its store, and returns the error n stopped with. n stopping
// with no error fails the test: a node runs until it is stopped.
func (c *Cluster) stoppedOnItsOwn(n *Node) error {
	c.t.Helper()
	var err error
	c.Eventually(func() bool {
		select {
		case err = <-n.done:
			return true
		default:
			return false
		}
	}, fmt.Sprintf("%s does not stop", n.Name))
	n.stop()
	n.stop = nil
	if err == nil {
		c.t.Fatalf("clustertest: %s stopped with no error", n.Name)
	}
	if closeErr := n.Core.Close(); closeErr != nil {
		c.t.Fatal(closeErr)
	}
	return err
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
// step, every node finishes all that the step set off before the next. The
// bubble's own time passes by each step too, as the wall time would: what a
// node waits for by that time, not by the fake clock, then happens as well.
// A node whose port stops waits so: http.Server.Shutdown polls by it for its
// connections to close (daemon.Core.runRole).
func (c *Cluster) Advance(d time.Duration) {
	for d > 0 {
		step := min(d, time.Second)
		c.clock.Advance(step)
		d -= step
		time.Sleep(step)
		synctest.Wait()
	}
}

// JumpWallClock moves the wall time of every node forward by d, and fires no
// timer: as when the machines were off for d, or their clocks jumped. A
// running node's timers go on from where they were.
func (c *Cluster) JumpWallClock(d time.Duration) {
	c.clock.Set(c.clock.Now().Add(d))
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

// nodeLog passes a node's log lines to the test log, and keeps them for
// logged. Nothing logs once the cluster's nodes have stopped: Run returns
// only once all it started has ended.
type nodeLog struct {
	t *testing.T

	mu    sync.Mutex
	lines []string
	hooks []logHook // of onLogged, not yet called
}

// logHook is a function to call as a node logs a line whose message
// contains msg.
type logHook struct {
	msg string
	f   func()
}

func (l *nodeLog) Write(p []byte) (int, error) {
	line := strings.TrimSuffix(string(p), "\n")
	l.t.Log(line)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
	return len(p), nil
}

// callHooks calls, and drops, the hooks that a line with message msg is due.
func (l *nodeLog) callHooks(msg string) {
	l.mu.Lock()
	var due []logHook
	l.hooks = slices.DeleteFunc(l.hooks, func(h logHook) bool {
		if strings.Contains(msg, h.msg) {
			due = append(due, h)
			return true
		}
		return false
	})
	l.mu.Unlock()
	for _, h := range due {
		h.f()
	}
}

// onLogged calls f, once, as n next logs a line whose message contains msg:
// in the goroutine that logs it, once the line is written, before its log
// call returns, so that f comes between what the node does before the line
// and what it does after. f may block: the node's other goroutines log on
// meanwhile.
func (n *Node) onLogged(msg string, f func()) {
	n.log.mu.Lock()
	defer n.log.mu.Unlock()
	n.log.hooks = append(n.log.hooks, logHook{msg: msg, f: f})
}

// logged returns the lines n has logged at level, in every run, whose
// message contains msg.
func (n *Node) logged(level slog.Level, msg string) []string {
	n.log.mu.Lock()
	defer n.log.mu.Unlock()
	var matching []string
	for _, line := range n.log.lines {
		if strings.Contains(line, " level="+level.String()+" ") && strings.Contains(line, msg) {
			matching = append(matching, line)
		}
	}
	return matching
}
