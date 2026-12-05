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

	run     *lanRun // nil while the work does not run
	resting bool    // the work failed since the last tick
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
	if w.run != nil && w.run.ip.Equal(ip) {
		return
	}
	w.stop()
	w.run = startLANRun(ctx, w.what, ip, w.work)
}

// failure returns a channel that is closed when the work stops on its own: a
// failure (failed). It is nil, which never fires, while the work does not
// run; a run stopped, or whose context ended, never closes it (lanRun).
func (w *lanWork) failure() <-chan struct{} { return w.run.failure() }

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
	w.run = nil
}

// lanRun is one run of a piece of work on the local network, at one
// address, in a goroutine of its own (startLANRun). A nil *lanRun is no run:
// it never fails, and stopping it does nothing.
type lanRun struct {
	ip     net.IP
	cancel context.CancelFunc
	done   chan struct{} // closed once the work has returned, however
	failed chan struct{} // closed once the work has stopped on its own, after err is set
	err    error         // why the work stopped on its own
}

// startLANRun runs work at ip, in a goroutine of its own, until ctx ends or
// the run is stopped. Work that returns while its context is live has
// stopped on its own, which is a failure (failure): the run's err says why,
// naming the work what if the work's own error does not. Work that returns
// once its context has ended did as it was told, whatever it returns: no
// failure, which the task that waits for one, and whose own context ends
// with the run's, must never see.
func startLANRun(ctx context.Context, what string, ip net.IP, work func(ctx context.Context, ip net.IP) error) *lanRun {
	ctx, cancel := context.WithCancel(ctx)
	r := &lanRun{ip: ip, cancel: cancel, done: make(chan struct{}), failed: make(chan struct{})}
	go func() {
		defer close(r.done)
		err := work(ctx, ip)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = fmt.Errorf("daemon: %s at %s stopped on its own", what, ip)
		}
		r.err = err
		close(r.failed)
	}()
	return r
}

// failure returns a channel that is closed once the run has stopped on its
// own, with err set, or nil, which never fires, if r is no run. A run that
// was stopped, or whose context ended, never closes it.
func (r *lanRun) failure() <-chan struct{} {
	if r == nil {
		return nil
	}
	return r.failed
}

// stop stops the run, if r is one, and waits for it to return.
func (r *lanRun) stop() {
	if r == nil {
		return
	}
	r.cancel()
	<-r.done
}
