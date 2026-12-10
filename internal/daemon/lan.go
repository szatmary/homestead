package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"net"

	"github.com/szatmary/homestead/internal/discovery"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/membership"
)

// This node on the local network (spec §10, "Discovery", "The cluster
// name"): every member announces itself, and browses for its peers
// (findPeers), and the leader holds the cluster's name (holdClusterName,
// clustername.go). Both run at this node's address on the local network
// (lanAddress), and run again at a new one when it changes (lanWork). A node
// whose port listens on loopback only, which nothing on the local network
// reaches, has none: it announces itself nowhere, and claims no name, but
// browses for its peers.

// lanInterval is how often a member looks at its address on the local
// network, and the leader at whether it still leads: membership.Interval,
// the heartbeat interval. Nothing announces either change: the machine's own
// responder does not tell the library of a new address (risk check 1), and a
// node ceases to lead as its member view and its peers' heartbeats say,
// which its other tasks watch for. The leader must give the name up within
// one heartbeat interval of ceasing to lead (spec §10), so it looks that
// often, and at its address at the same looks.
const lanInterval = membership.Interval

// lanAddress returns this node's address on the local network now, where
// its port is reached from the LAN: the address it announces itself at,
// and, while it leads, claims the cluster's name with. That is the IP its
// port listens on, if ListenAddr names one; or, as by default, if the port
// listens on every address, the machine's address there, as the Discoverer
// finds it, which changes as the machine's network does. A node whose port
// listens on loopback only has none (listensOnLoopback): asking for it is a
// programming error, and panics.
func (c *Core) lanAddress() (net.IP, error) {
	switch {
	case c.listensOnLoopback():
		panic("daemon: lanAddress of a node whose port listens on loopback only, which nothing on the local network reaches")
	case c.listenIP != nil:
		return c.listenIP, nil
	}
	return c.cfg.Discoverer.LANAddress()
}

// listensOnLoopback reports whether this node's port listens on loopback
// only, which nothing on the local network reaches.
func (c *Core) listensOnLoopback() bool { return c.listenIP.IsLoopback() }

// findPeers announces this node on the local network, and browses it for
// its peers, until ctx ends. An announcement of this cluster, by its
// fingerprint, is an address hint for the Table, which keeps those of
// members only (Hint): a dial candidate, which the peer checks decide
// whether to trust as they decide for any (ca.VerifyPeer). An announcement
// of another cluster is ignored. A node whose port listens on loopback only
// announces nothing, and only browses (browseForPeers).
//
// It looks at the node's address every lanInterval (lanAddress), and
// announces and browses again at a new one; a node that only browses looks
// at the machine's, and browses again at a new one. A failure is logged at
// Warn, once until it changes, and the work that runs again for a look at
// Info (lanWork): the node runs on meanwhile with the addresses peers.json
// and its peers' heartbeats give it.
func (c *Core) findPeers(ctx context.Context) error {
	tick := c.cfg.Clock.NewTicker(lanInterval)
	defer tick.Stop()
	var w *lanWork
	if c.listensOnLoopback() {
		w = c.newLANWork("browsing the local network for peers", slog.LevelWarn, c.cfg.Discoverer.LANAddress, c.browseForPeers)
	} else {
		w = c.newLANWork("discovery on the local network", slog.LevelWarn, c.lanAddress, c.announceAndBrowse)
	}
	defer w.stop()
	for {
		w.look(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-w.failure():
			w.failed()
		case <-tick.C():
			w.tick()
		}
	}
}

// announceAndBrowse announces this node at ip, with its port, and takes
// what a browse finds (takeAnnouncements), until ctx ends, or until either
// stops, which is an error.
func (c *Core) announceAndBrowse(ctx context.Context, ip net.IP) error {
	tasks, ctx := newTaskGroup(ctx)
	self := discovery.Announcement{Cluster: c.fingerprint, Node: c.id.ID, Addr: net.JoinHostPort(ip.String(), c.port)}
	tasks.start("announcing this node", func() error { return c.cfg.Discoverer.Announce(ctx, self) })
	tasks.start("browsing for peers", func() error { return c.takeAnnouncements(ctx) })
	return tasks.wait()
}

// browseForPeers takes what a browse finds (takeAnnouncements), and
// announces nothing, until ctx ends, or until the browse stops, which is an
// error: findPeers' work on a node whose port listens on loopback only. The
// machine's address, at which findPeers browses again when it changes,
// plays no other part in it.
func (c *Core) browseForPeers(ctx context.Context, _ net.IP) error {
	return c.takeAnnouncements(ctx)
}

// takeAnnouncements browses the local network until ctx ends, and hints the
// Table with each announcement of this cluster it finds. The Table drops,
// with no error, a hint for this node itself or for a node that is not a
// member; it refuses one whose address is not a node address, which is
// logged at Warn: the node runs on without it.
func (c *Core) takeAnnouncements(ctx context.Context) error {
	found, err := c.cfg.Discoverer.Browse(ctx)
	if err != nil {
		return err
	}
	for a := range found {
		if a.Cluster != c.fingerprint {
			continue // another cluster's member: never a peer of this node
		}
		if err := c.table.Hint(membership.PeerAddr{ID: a.Node, Addr: a.Addr}); err != nil {
			c.cfg.Log.Warn("discovery: ignored an announcement of this cluster", "node", a.Node, "addr", a.Addr, "err", err)
		}
	}
	return nil
}

// lanWork keeps one piece of work on the local network running at an
// address there, which address gives, for a task that looks every
// lanInterval (look): it starts the work at the address, starts it again at
// a new one, and stops it when asked. A failure, of the address or of the
// work, is logged to failures, once until it changes: the work rests until
// the next tick, so that work that fails at once is not started again and
// again, and its failure is over once it has run from one tick to the next.
//
// Only its task's goroutine uses it.
type lanWork struct {
	what     string                                     // the work, as its log lines name it
	address  func() (net.IP, error)                     // the address the work runs at now
	work     func(ctx context.Context, ip net.IP) error // runs until ctx ends
	failures *failurelog.Log[struct{}]

	run     *workRun // nil while the work does not run
	ip      net.IP   // the address the run is at
	resting bool     // the work failed since the last tick
}

// newLANWork returns the lanWork that runs work, named what, at the address
// that address gives, logging its failures to c's log at level.
func (c *Core) newLANWork(what string, level slog.Level, address func() (net.IP, error), work func(ctx context.Context, ip net.IP) error) *lanWork {
	return &lanWork{what: what, address: address, work: work, failures: failurelog.New[struct{}](c.cfg.Log, level, "")}
}

// look runs the work at its address now, unless it rests: it leaves a run at
// that address as it is, and starts the work again at a new one. An address
// it cannot find is a failure.
func (w *lanWork) look(ctx context.Context) {
	if w.resting {
		return
	}
	ip, err := w.address()
	if err != nil {
		w.stop()
		w.rest(err)
		return
	}
	if w.run != nil && w.ip.Equal(ip) {
		return
	}
	w.stop()
	w.run = startWorkRun(ctx, fmt.Sprintf("%s at %s", w.what, ip), func(ctx context.Context) error { return w.work(ctx, ip) })
	w.ip = ip
}

// failure returns a channel that is closed when the work stops on its own: a
// failure (failed). It is nil, which never fires, while the work does not
// run; a run stopped, or whose context ended, never closes it (workRun).
func (w *lanWork) failure() <-chan struct{} { return w.run.stoppedOnItsOwn() }

// failed takes the end of a run that stopped on its own (failure): a
// failure, with its error.
func (w *lanWork) failed() {
	err := w.run.err
	w.stop()
	w.rest(err)
}

// rest logs err, a failure, and rests the work until the next tick.
func (w *lanWork) rest(err error) {
	w.failures.Failed(struct{}{}, w.what+" failed: the node runs on without it, and tries again", err)
	w.resting = true
}

// tick ends the rest; and the work's failure, if it has run since the last
// tick.
func (w *lanWork) tick() {
	if w.run != nil {
		w.failures.Recovered(struct{}{}, w.what+" works again")
	}
	w.resting = false
}

// idle closes the work's failure, which the work, no longer wanted, does
// not run to mend, saying why.
func (w *lanWork) idle(why string) {
	w.failures.Recovered(struct{}{}, w.what+" stopped: "+why)
}

// stop stops the work, if it runs, and waits for it to return.
func (w *lanWork) stop() {
	w.run.stop()
	w.run, w.ip = nil, nil
}
