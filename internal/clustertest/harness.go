// Package clustertest runs several nodes, each a daemon.Core, in one test
// process (spec §17, "Cluster tests"): on a fake clock that the test moves,
// with a clock offset per node, over an in-memory network whose links the
// test can cut. The machines are on a local network (lan.go) on which
// discovery finds nothing, so the nodes find each other only through their
// joins, peers.json and heartbeats; a test of discovery asks for a network
// on which they find each other as multicast DNS would have them (NewOnLAN).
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
	"net/http"
	"net/netip"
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
	"github.com/szatmary/homestead/internal/imagebuild/imagebuildtest"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/rank"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/release/releasetest"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// testVersion is the Homestead version of every node of a Cluster.
const testVersion = "v0.0.0-test"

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
	lan   *lan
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
	// addr is where the node dials from, and listens, unless it listens on
	// loopback only: its machine's address on the LAN as the node last
	// started (Readdress), and the default port.
	addr  string
	facts *pb.Facts
	gpu   nodeinfo.GPUSource // the machine's GPU: none, unless the test gives it one
	// engine is the machine's containers, in memory, which outlast the
	// node's restarts, as a machine's files do.
	engine *workloadtest.Engine
	// podman is the machine's podman, as image builds run it.
	podman *imagebuildtest.Podman
	// storage is the machine's storage-client, in memory, which outlasts
	// the node's restarts too.
	storage *storageClient
	// services is the machine's services container, in memory, which
	// outlasts the node's restarts too.
	services *servicesContainer
	clock    *nodeClock
	log      *nodeLog
	stop     context.CancelFunc // nil while the node is stopped
	done     chan error         // Run's result

	// listenHost is the host of the node's listen address: none, as a
	// daemon's by default, which listens on every address of the machine
	// (listener), unless the test has the node listen on loopback only
	// (InitOnLoopback).
	listenHost string
	// dataLevel is the data level the node's build understands
	// (daemon.Config.DataLevel): this build's, unless the test has the node
	// run another release (newOlderNode).
	dataLevel uint32
	// version is the release the node runs (daemon.Config.Version), releases
	// where it finds others, and fixHelper what its root helper does: by
	// default testVersion, none, and nothing (updates_test.go).
	version   string
	releases  *release.Fetcher
	fixHelper func() ([]byte, error)
	// pullsAddr is the address of the node's loopback port, at which its
	// machine pulls the cluster's images (the registry-port setting): a
	// loopback address of its own, as the in-memory network has one
	// loopback for every machine.
	pullsAddr string
	// pulls is the HTTP transport of the machine's own calls to its
	// loopback port, as the tests (pullsAt) make them.
	pulls *http.Transport
}

// New returns an empty Cluster, whose nodes' discovery finds nothing: a
// cluster must form, and keep a leader, without it. t must be a synctest
// bubble's: New panics otherwise. Every node still running when the test
// ends is stopped.
func New(t *testing.T) *Cluster {
	t.Helper()
	return newCluster(t, false)
}

// NewOnLAN returns an empty Cluster, as New does, whose nodes find each
// other by discovery too: what each announces reaches every other's browse,
// as multicast DNS would have it. Only a test of discovery asks for it.
func NewOnLAN(t *testing.T) *Cluster {
	t.Helper()
	return newCluster(t, true)
}

// newCluster returns an empty Cluster whose nodes' announcements reach each
// other's browses if multicast is true.
func newCluster(t *testing.T, multicast bool) *Cluster {
	t.Helper()
	synctest.Wait() // panics outside a bubble, here rather than at the first Advance
	// The fake clock starts at the bubble's time, which Advance moves on with
	// it, as one wall clock: the services, which read the bubble's, then
	// take the certificates the daemons issue by the fake one.
	fake := clock.NewFake(time.Now())
	return &Cluster{t: t, clock: fake, net: newNetwork(), lan: newLAN(fake, multicast)}
}

// Init starts the first node, made a cluster's first member by Bootstrap: its
// priority is NORMAL, and its tier 2.
func (c *Cluster) Init() *Node {
	c.t.Helper()
	n := c.newNode(2)
	c.bootstrap(n)
	return n
}

// InitOnLoopback starts the first node, as Init does, with its port
// listening on loopback only, as a test's daemon may: nothing on the LAN
// reaches it.
func (c *Cluster) InitOnLoopback() *Node {
	c.t.Helper()
	n := c.newNode(2)
	n.listenHost = "127.0.0.1"
	c.bootstrap(n)
	return n
}

// bootstrap starts n, new, as a cluster's first member (Init).
func (c *Cluster) bootstrap(n *Node) {
	c.t.Helper()
	core, err := daemon.NewCore(c.config(n))
	if err != nil {
		c.t.Fatal(err)
	}
	if err := core.Bootstrap(n.Name); err != nil {
		c.t.Fatal(err)
	}
	c.run(n, core)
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
	c.Start(n)
}

// join starts joining n, a new node that is not running, to the cluster
// through the member at addr, until ctx ends. It returns the join's progress,
// and the ID of the identity the join made for n.
func (c *Cluster) join(ctx context.Context, n *Node, addr string) (<-chan join.Progress, uuid.UUID) {
	c.t.Helper()
	progress, err := join.Join(ctx, join.Config{
		Dir:       n.dir,
		Name:      n.Name,
		Hostname:  n.hostname,
		Addr:      addr,
		Facts:     n.facts,
		Podman:    join.PodmanOf(n.engine.Checks(ctx)),
		DataLevel: n.dataLevel,
		Dialer:    c.net.dialer(n.addr),
		Clock:     n.clock,
		Log:       n.logger(),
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

// newNode adds a node, not yet started, on a machine of tier, with an
// address of its own on the LAN.
func (c *Cluster) newNode(tier int) *Node {
	c.t.Helper()
	name := fmt.Sprintf("node%d", len(c.nodes)+1)
	n := &Node{
		Name:     name,
		hostname: name,
		dir:      c.t.TempDir(),
		facts:    factsForTier(c.t, tier),
		gpu:      noGPU{},
		clock:    &nodeClock{fake: c.clock},
		log:      &nodeLog{t: c.t},

		dataLevel: records.DataLevel,
		version:   testVersion,
		releases:  releasetest.None(),
		fixHelper: func() ([]byte, error) { return nil, nil }, // a test node has no root's jobs
	}
	n.engine = workloadtest.New(n.clock)
	n.podman = &imagebuildtest.Podman{Out: imagebuildtest.Layout}
	n.services = newServicesContainer(c.net, n)
	n.pullsAddr = net.JoinHostPort(fmt.Sprintf("127.0.0.%d", len(c.nodes)+1), fmt.Sprint(transport.DefaultRegistryPort))
	n.pulls = &http.Transport{DialContext: c.net.dialer(n.pullsAddr).DialContext}
	n.storage = &storageClient{clock: n.clock}
	c.lan.assign(n)
	c.place(n)
	c.nodes = append(c.nodes, n)
	// Registered after n's directory, so that it runs before the directory
	// is removed (testing.T.Cleanup): a node may still write its files as it
	// stops, as when a compaction of its store ends its last run.
	c.t.Cleanup(func() {
		if n.stop != nil {
			if err := c.stop(n); err != nil {
				c.t.Error(err)
			}
		}
		if err := n.services.stop(); err != nil {
			c.t.Error(err)
		}
		n.pulls.CloseIdleConnections()
	})
	return n
}

// place makes n, which is not running, listen and dial at its machine's
// address now.
func (c *Cluster) place(n *Node) {
	n.addr = net.JoinHostPort(c.lan.ipOf(n).String(), fmt.Sprint(transport.DefaultPort))
}

// Readdress gives n's machine a new address on the LAN, as when DHCP gives
// it another. A stopped node starts at it. A running node's Discoverer
// reports it at once, but the in-memory network does not move a listener:
// the node is reached at the address it started at until it starts again.
func (c *Cluster) Readdress(n *Node) {
	c.lan.assign(n)
	if n.stop == nil {
		c.place(n)
	}
}

// config is n's daemon configuration.
func (c *Cluster) config(n *Node) daemon.Config {
	return daemon.Config{
		DataDir:        n.dir,
		ListenAddr:     net.JoinHostPort(n.listenHost, fmt.Sprint(transport.DefaultPort)),
		Hostname:       n.hostname,
		Facts:          n.facts,
		Version:        n.version,
		DataLevel:      n.dataLevel,
		Clock:          n.clock,
		Dialer:         c.net.dialer(n.addr),
		Listen:         c.listener(n),
		ListenPacket:   c.packetListener(n),
		Discoverer:     discoverer{lan: c.lan, node: n},
		GPU:            n.gpu,
		Engine:         n.engine,
		WebProbe:       workloadtest.NoWeb,
		Registry:       everyImage{},
		Podman:         n.podman,
		StorageClient:  n.storage.client(),
		FixHelper:      n.fixHelper,
		Releases:       n.releases,
		CheckUpdatable: releasetest.Updatable,
		Services:       n.services,
		Log:            n.logger(),
	}
}

// listener is n's Config.Listen. An address with no host listens on every
// address of n's machine, which on the in-memory network is the one the
// node started at, n.addr; an address with a host listens at it.
func (c *Cluster) listener(n *Node) func(addr string) (net.Listener, error) {
	return func(addr string) (net.Listener, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("clustertest: %s listens on %q: %w", n.Name, addr, err)
		}
		// Each machine has a loopback address of its own, at which its pulls
		// are. The node's own port stays where its ListenAddr says.
		if host == "127.0.0.1" && port != fmt.Sprint(transport.DefaultPort) {
			loopback, _, err := net.SplitHostPort(n.pullsAddr)
			if err != nil {
				return nil, err
			}
			addr = net.JoinHostPort(loopback, port)
		}
		if host == "" {
			ip, _, err := net.SplitHostPort(n.addr)
			if err != nil {
				return nil, err
			}
			addr = net.JoinHostPort(ip, port)
		}
		return c.net.listen(addr)
	}
}

// packetListener is n's Config.ListenPacket: an address with no host opens
// a socket at the IP of n's machine, as listener listens at n.addr; one
// with a host, at it.
func (c *Cluster) packetListener(n *Node) func(addr string) (net.PacketConn, error) {
	return func(addr string) (net.PacketConn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("clustertest: %s listens for UDP on %q: %w", n.Name, addr, err)
		}
		if host == "" {
			host, _, err = net.SplitHostPort(n.addr)
			if err != nil {
				return nil, fmt.Errorf("clustertest: %s is at %q: %w", n.Name, n.addr, err)
			}
		}
		at, err := netip.ParseAddrPort(net.JoinHostPort(host, port))
		if err != nil {
			return nil, fmt.Errorf("clustertest: %s listens for UDP on %q: %w", n.Name, addr, err)
		}
		return c.net.listenPacket(at)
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

// Start starts n, stopped, again, from its files, at its machine's address
// now. It knows the peers whose addresses its files hold (peers.json), and
// learns the rest from heartbeats, as a real node does.
func (c *Cluster) Start(n *Node) {
	c.t.Helper()
	c.run(n, c.restarted(n))
}

// StartRemoved starts n, stopped, again, from its files, as a node that its
// cluster has removed while it was off: it learns so from the first member
// it reaches, and stops on its own. It returns the error n stopped with.
func (c *Cluster) StartRemoved(n *Node) error {
	c.t.Helper()
	c.launch(n, c.restarted(n))
	return c.stoppedOnItsOwn(n)
}

// restarted returns the Core of n, stopped, from its files, at its machine's
// address now.
func (c *Cluster) restarted(n *Node) *daemon.Core {
	c.t.Helper()
	if n.stop != nil {
		c.t.Fatalf("clustertest: start %s: it is running", n.Name)
	}
	c.place(n)
	core, err := daemon.NewCore(c.config(n))
	if err != nil {
		c.t.Fatal(err)
	}
	return core
}

// run runs core as n, until it is stopped. A node that stops as it starts
// fails the test.
func (c *Cluster) run(n *Node, core *daemon.Core) {
	c.t.Helper()
	c.launch(n, core)
	synctest.Wait()
	select {
	case err := <-n.done:
		n.stop = nil
		c.t.Fatalf("clustertest: %s stopped as it started: %v", n.Name, err)
	default:
	}
}

// launch runs core as n, in the background.
func (c *Cluster) launch(n *Node, core *daemon.Core) {
	ctx, stop := context.WithCancel(context.Background())
	n.Core, n.stop, n.done = core, stop, make(chan error, 1)
	go func() { n.done <- core.Run(ctx) }()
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

// HoldDials holds every connection that a opens to b, at b's address now,
// until release: as on a slow link, where a's first call to a node it has not
// called before takes its time. Each dial waits until release, or until the
// call it is for gives up. The connections that b opens to a, and those open
// already, are left as they are, so b's calls to a, its heartbeats among
// them, go through meanwhile.
func (c *Cluster) HoldDials(a, b *Node) (release func()) {
	return c.net.hold(a.addr, b.addr)
}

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

// tierFacts are the facts of a machine of each capability tier: each a Linux
// one, which can run containers, with an encrypted disk, as a node that may
// store the CA has; the two with 8 cores, a mini PC and a laptop, with an
// amd64 CPU, and the boards with an arm64 one.
var tierFacts = map[int]*pb.Facts{
	1: {Os: "linux", Arch: "amd64", Cores: 8, MemBytes: 16 << 30, Wired: true, DiskEncryption: pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED},
	2: {Os: "linux", Arch: "arm64", Cores: 4, MemBytes: 4 << 30, DiskEncryption: pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED},
	3: {Os: "linux", Arch: "arm64", Cores: 2, MemBytes: 2 << 30, DiskEncryption: pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED},
	4: {Os: "linux", Arch: "amd64", Cores: 8, MemBytes: 16 << 30, Battery: true, DiskEncryption: pb.DiskEncryption_DISK_ENCRYPTION_ENCRYPTED},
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
func (c *nodeClock) Elapsed() time.Duration                 { return c.fake.Elapsed() }
func (c *nodeClock) NewTicker(d time.Duration) clock.Ticker { return c.fake.NewTicker(d) }
func (c *nodeClock) After(d time.Duration) <-chan time.Time { return c.fake.After(d) }

// noGPU is a machine with no GPU.
type noGPU struct{}

func (noGPU) Read(context.Context) (nodeinfo.GPUReading, error) { return nodeinfo.GPUReading{}, nil }

// everyImage is the image registry the machines reach, but the cluster's
// own, which each daemon reads itself: it publishes every image for Linux on
// both CPU types the machines have (tierFacts), each image names imageFolders,
// and each tag, newestDigest.
type everyImage struct{}

// imageFolders are the folders every image names.
var imageFolders = []string{"/config"}

func (everyImage) Platforms(context.Context, string) ([]registry.Platform, error) {
	return []registry.Platform{{OS: "linux", Arch: "amd64"}, {OS: "linux", Arch: "arm64"}}, nil
}

// newestDigest is the digest that every tag names.
var newestDigest = "sha256:" + strings.Repeat("2", 64)

func (everyImage) Digest(context.Context, string) (string, error)  { return newestDigest, nil }
func (everyImage) Version(context.Context, string) (string, error) { return "", nil }

func (everyImage) Folders(context.Context, string) ([]string, error) {
	return slices.Clone(imageFolders), nil
}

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
