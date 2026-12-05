package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"net"

	"github.com/szatmary/homestead/internal/discovery"
	"github.com/szatmary/homestead/internal/membership"
)

// This node on the local network (spec §10, "Discovery", "The cluster
// name"): every member announces itself, and browses for its peers
// (findPeers), and the leader holds the cluster's name (holdClusterName,
// clustername.go). Both run at the machine's address on the local network,
// as the Discoverer finds it (Discoverer.LANAddress), and run again at the
// new address when it changes (lanWork).

// lanInterval is how often a member looks at its machine's address on the
// local network, and the leader at whether it still leads: membership.
// Interval, the heartbeat interval. Nothing announces either change: the
// machine's own responder does not tell the library of a new address (risk
// check 1), and a node ceases to lead as its member view and its peers'
// heartbeats say, which its other tasks watch for. The leader must give the
// name up within one heartbeat interval of ceasing to lead (spec §10), so it
// looks that often, and at its address at the same looks.
const lanInterval = membership.Interval

// findPeers announces this node on the local network, and browses it for
// its peers, until ctx ends. An announcement of this cluster, by its
// fingerprint, is an address hint for the Table, which keeps those of
// members only (Hint): a dial candidate, which the peer checks decide
// whether to trust as they decide for any (ca.VerifyPeer). An announcement
// of another cluster is ignored.
//
// It looks at the machine's address every lanInterval, and announces and
// browses again at a new one. A failure is logged at Warn, once until it
// changes, and the work that runs again for a look at Info (lanWork): the
// node runs on meanwhile with the addresses peers.json and its peers'
// heartbeats give it.
func (c *Core) findPeers(ctx context.Context) error {
	tick := c.cfg.Clock.NewTicker(lanInterval)
	defer tick.Stop()
	w := c.newLANWork("discovery on the local network", slog.LevelWarn, c.announceAndBrowse)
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

// lanWork keeps one piece of work on the local network running at the
// machine's address there, for a task that looks every lanInterval (look):
// it starts the work at the address, starts it again at a new one, and
// stops it when asked. A failure, of the address or of the work, is logged
// to failures, once until it changes: the work rests until the next tick,
// so that work that fails at once is not started again and again, and its
// failure is over once it has run from one tick to the next.
//
// Only its task's goroutine uses it.
type lanWork struct {
	what      string // the work, as its log lines name it
	discovery discovery.Discoverer
	work      func(ctx context.Context, ip net.IP) error // runs until ctx ends
	failures  *failureLog[struct{}]

	run     *workRun // nil while the work does not run
	ip      net.IP   // the address the run is at
	resting bool     // the work failed since the last tick
}

// newLANWork returns the lanWork that runs work, named what, logging its
// failures to c's log at level.
func (c *Core) newLANWork(what string, level slog.Level, work func(ctx context.Context, ip net.IP) error) *lanWork {
	return &lanWork{what: what, discovery: c.cfg.Discoverer, work: work, failures: newFailureLog[struct{}](c.cfg.Log, level, "")}
}

// look runs the work at the machine's address now, unless it rests: it
// leaves a run at that address as it is, and starts the work again at a new
// one. An address it cannot find is a failure.
func (w *lanWork) look(ctx context.Context) {
	if w.resting {
		return
	}
	ip, err := w.discovery.LANAddress()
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
	w.failures.failed(struct{}{}, w.what+" failed: the node runs on without it, and tries again", err)
	w.resting = true
}

// tick ends the rest; and the work's failure, if it has run since the last
// tick.
func (w *lanWork) tick() {
	if w.run != nil {
		w.failures.recovered(struct{}{}, w.what+" works again")
	}
	w.resting = false
}

// idle closes the work's failure, which the work, no longer wanted, does
// not run to mend, saying why.
func (w *lanWork) idle(why string) {
	w.failures.recovered(struct{}{}, w.what+" stopped: "+why)
}

// stop stops the work, if it runs, and waits for it to return.
func (w *lanWork) stop() {
	w.run.stop()
	w.run, w.ip = nil, nil
}
