package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"time"

	"github.com/szatmary/homestead/internal/discovery"
	"github.com/szatmary/homestead/internal/membership"
)

// This node on the local network (spec §10, "Discovery", "The cluster
// name"): every member announces itself, and browses for its peers
// (findPeers), and the leader claims the cluster's name (holdClusterName).
// Both run at the machine's address on the local network, as the
// Discoverer finds it (Discoverer.LANAddress), and run again at the new
// address when it changes (lanWork).

// lanInterval is how often a member looks at its machine's address on the
// local network, and the leader at whether it still leads: membership.
// Interval, the heartbeat interval. Nothing announces either change: the
// machine's own responder does not tell the library of a new address (risk
// check 1), and a node ceases to lead as its member view and its peers'
// heartbeats say, which its other tasks watch for. The leader must give the
// name up within one heartbeat interval of ceasing to lead (spec §10), so it
// looks that often, and at its address at the same looks.
const lanInterval = membership.Interval

// claimDelay is how long this node leads before it claims the cluster's
// name. The node that led before it gives the name up at its next look,
// within lanInterval of ceasing to lead, which may be as late as this one
// begins to lead; mDNS renames a claim made while another machine still
// holds the name, as homestead-2 (spec §10). Twice lanInterval lets the
// other give it up first.
const claimDelay = 2 * lanInterval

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
		case <-w.ended():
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

// holdClusterName claims the cluster's name, discovery.ClusterName, at the
// machine's address on the local network, while this node leads, until ctx
// ends (spec §10, "The cluster name"). It claims it claimDelay after it
// begins to lead, claims it again at a new address, and gives it up when it
// ceases to lead. It looks every lanInterval, and when the Table changes:
// it gives the name up within lanInterval of ceasing to lead. A failure is
// logged at Error, once until it changes, and the claim that holds again
// for a look at Info (lanWork): meanwhile the name does not reach the
// cluster.
//
// It is one of the tasks of a node that holds a store, which alone can
// lead: a role change drains it with the rest, and the claim with it.
func (c *Core) holdClusterName(ctx context.Context) error {
	tick := c.cfg.Clock.NewTicker(lanInterval)
	defer tick.Stop()
	w := c.newLANWork("claiming the cluster's name on the local network", slog.LevelError, c.cfg.Discoverer.AnnounceClusterName)
	defer w.stop()
	leading := false
	var due <-chan time.Time // fires claimDelay after this node began to lead, until it has
	for {
		tableChanged := c.table.OnChange()
		switch {
		case !c.IsLeader():
			if w.running() {
				c.cfg.Log.Info("this node no longer leads: it gives up the cluster's name on the local network", "name", discovery.ClusterName)
			}
			w.stop()
			w.idle("this node does not lead")
			leading, due = false, nil
		case !leading:
			leading, due = true, c.cfg.Clock.After(claimDelay)
		case due == nil:
			if ip, started := w.look(ctx); started {
				c.cfg.Log.Info("this node leads: it claims the cluster's name on the local network", "name", discovery.ClusterName, "ip", ip)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tableChanged:
		case <-due:
			due = nil
		case <-w.ended():
			w.failed()
		case <-tick.C():
			w.tick()
		}
	}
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

// lanRun is one run of a lanWork's work, at one address, in a goroutine of
// its own.
type lanRun struct {
	ip     net.IP
	cancel context.CancelFunc
	done   chan struct{} // closed once the work has returned
	err    error         // why the work stopped on its own; set before done closes
}

// newLANWork returns the lanWork that runs work, named what, logging its
// failures to c's log at level.
func (c *Core) newLANWork(what string, level slog.Level, work func(ctx context.Context, ip net.IP) error) *lanWork {
	return &lanWork{what: what, discovery: c.cfg.Discoverer, work: work, failures: newFailureLog[struct{}](c.cfg.Log, level, "")}
}

// look runs the work at the machine's address now, unless it rests, and
// returns the address, and whether it started the work there. An address
// it cannot find is a failure.
func (w *lanWork) look(ctx context.Context) (net.IP, bool) {
	if w.resting {
		return nil, false
	}
	ip, err := w.discovery.LANAddress()
	if err != nil {
		w.stop()
		w.rest(err)
		return nil, false
	}
	if w.run != nil && w.run.ip.Equal(ip) {
		return ip, false
	}
	w.stop()
	ctx, cancel := context.WithCancel(ctx)
	r := &lanRun{ip: ip, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(r.done)
		r.err = w.work(ctx, ip)
		if r.err == nil && ctx.Err() == nil {
			r.err = fmt.Errorf("daemon: %s at %s stopped on its own", w.what, ip)
		}
	}()
	w.run = r
	return ip, true
}

// running reports whether the work runs.
func (w *lanWork) running() bool { return w.run != nil }

// ended returns a channel that is closed when the work stops on its own: a
// failure (failed). It is nil, which never fires, while the work does not
// run.
func (w *lanWork) ended() <-chan struct{} {
	if w.run == nil {
		return nil
	}
	return w.run.done
}

// failed takes the end of a run that stopped on its own: a failure.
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
	if w.run == nil {
		return
	}
	w.run.cancel()
	<-w.run.done
	w.run = nil
}
