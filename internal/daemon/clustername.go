package daemon

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"sync/atomic"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/discovery"
	"github.com/szatmary/homestead/internal/failurelog"
)

// The cluster's name on the local network (spec §10, "The cluster name"):
// the leader holds discovery.ClusterName itself, or no name at all, and the
// first leader to hold it keeps it while it leads. mDNS alone would not have
// it so: brutella/dnssd gives a name that two hosts claim to the higher
// address, not to the one that held it first, and renames the other's claim,
// as homestead-2, with nothing said (discovery's announceHost). So the
// leader asks who holds the name (Discoverer.ClusterNameHolders) before it
// claims it, and while it holds it (nameHold).

// claimDelay is how long this node leads before it asks who holds the
// cluster's name. The node that led before it gives the name up at its next
// look, within lanInterval of ceasing to lead, which may be as late as this
// one begins to lead: twice lanInterval lets the other give it up first, so
// that a hand-off finds no other host holding the name, and says nothing of
// it.
const claimDelay = 2 * lanInterval

// nameFreeAfter is how long no other host must answer for the cluster's
// name before a leader that does not hold it claims it: a name whose holder
// gives it up, as another cluster's leader that stops, or the other side's
// leader as a split heals, is claimed within it. The leader asks every
// lanInterval meanwhile, so fifteen questions in a row go unanswered.
// Wi-Fi sends multicast once, with no retry, and a host may miss it: one
// question in five to a Raspberry Pi went unanswered on the owner's LAN. A
// lost answer that freed the name would have this node take it from its
// holder for good, if this node's address is the higher; fifteen in a row
// are no loss, but a holder gone. Half a minute is soon enough for a name
// that changes hands only when a leader does.
//
// A leader that holds the name asks whether its claim still answers for it
// once each nameFreeAfter, so that a claim renamed is withdrawn within it,
// as a name come free is claimed within it: asking more often would only
// add multicast, which every host on the LAN hears.
const nameFreeAfter = 15 * lanInterval

// nameFreeQuestions is how many questions in a row, one each lanInterval,
// no other host must answer for the name to be free: nameFreeAfter's worth.
// The leader counts questions, not time, so that a jump of the machine's
// clock, as a Raspberry Pi's has when it boots, frees no name.
const nameFreeQuestions = int(nameFreeAfter / lanInterval)

// holdClusterName holds the cluster's name, discovery.ClusterName, at this
// node's address on the local network (lanAddress), while this node leads,
// until ctx ends: from claimDelay after it begins to lead, it asks who holds
// the name, and claims it once it is free (nameHold.at). It runs again at a
// new address, where it claims the name at once if it held it, and gives the
// name up when it ceases to lead. It looks every lanInterval, and when the
// Table changes: it gives the name up within lanInterval of ceasing to lead.
// A failure of the node's address, or of the claim, is logged at Error, once
// until it changes, and the hold that works again for a look at Info
// (lanWork): meanwhile the name does not reach the cluster. A question that
// fails changes nothing, and is logged at Warn (nameHold.at).
//
// It is one of the tasks of a node that holds a store, which alone can
// lead: a role change drains it with the rest, and the claim with it. A
// node whose port listens on loopback only has no address on the local
// network, and does not run it (runRole).
func (c *Core) holdClusterName(ctx context.Context) error {
	tick := c.cfg.Clock.NewTicker(lanInterval)
	defer tick.Stop()
	hold := &nameHold{holds: &c.holdsClusterName, log: c.cfg.Log, clock: c.cfg.Clock, discovery: c.cfg.Discoverer, questions: failurelog.New[struct{}](c.cfg.Log, slog.LevelWarn, "")}
	w := c.newLANWork("holding the cluster's name on the local network", slog.LevelError, c.lanAddress, hold.at)
	defer func() {
		w.stop()
		hold.holds.Store(false)
	}()
	leading := false
	var due <-chan time.Time // fires claimDelay after this node began to lead, until it has
	for {
		tableChanged := c.table.OnChange()
		switch {
		case !c.IsLeader():
			w.stop()
			hold.release()
			w.idle("this node does not lead")
			leading, due = false, nil
		case !leading:
			leading, due = true, c.cfg.Clock.After(claimDelay)
		case due == nil:
			w.look(ctx)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tableChanged:
		case <-due:
			due = nil
		case <-w.failure():
			w.failed()
		case <-tick.C():
			w.tick()
		}
	}
}

// nameHold is this node's hold on the cluster's name while it leads: whether
// it claims the name, and what its questions have found of who else holds
// it. The runs of at, one at each of the node's addresses in turn, share it:
// only one runs at a time (lanWork), and holdClusterName releases it,
// between them, when the node ceases to lead.
type nameHold struct {
	log       *slog.Logger
	clock     clock.Clock
	discovery discovery.Discoverer
	questions *failurelog.Log[struct{}] // of the questions that fail

	holds  *atomic.Bool // this node claims the name: Core.holdsClusterName
	quiet  int          // the questions in a row that no other host answered
	warned bool         // it has said, since it last claimed the name, which hosts hold it
}

// release gives the hold up, as this node ceases to lead, once its claim has
// stopped (lanWork.stop): it says so, if it held the name, forgets what its
// questions found, and closes their failure, as it asks no more.
func (h *nameHold) release() {
	if h.holds.Load() {
		h.log.Info("this node no longer leads: it gives up the cluster's name on the local network", "name", discovery.ClusterName)
	}
	h.holds.Store(false)
	h.quiet, h.warned = 0, false
	h.questions.Recovered(struct{}{}, "asking who holds the cluster's name on the local network stopped: this node does not lead")
}

// at holds the name at ip, the node's address, until ctx ends. It asks
// who holds the name at once, and then every lanInterval, or every
// nameFreeAfter while this node holds it, and claims the name, or withdraws
// its claim, as the answers say (take). A node that held the name at its
// address before, or before its claim failed, claims it at ip at once: the
// name moves with the machine.
//
// A question that fails, as a send on a busy Wi-Fi may, changes nothing:
// the node holds the name, or does not, as it did, and asks again in
// lanInterval. The failure is logged at Warn, once until it changes, and
// the questions that work again at Info. A claim that stops on its own ends
// at, with the error.
func (h *nameHold) at(ctx context.Context, ip net.IP) error {
	tick := h.clock.NewTicker(lanInterval)
	defer tick.Stop()
	var claim *workRun // the claim at ip, while this node holds the name
	defer func() { claim.stop() }()
	wait := 0 // the ticks until the next question
	if h.holds.Load() {
		h.log.Info("this node holds the cluster's name on the local network: it claims it again, at its address now", "name", discovery.ClusterName, "ip", ip)
		claim, wait = h.claim(ctx, ip), nameFreeQuestions
	}
	for {
		if wait == 0 {
			holders, err := h.discovery.ClusterNameHolders(ctx, ip)
			if ctx.Err() != nil {
				return nil
			}
			wait = 1
			if err != nil {
				h.questions.Failed(struct{}{}, "asking who holds the cluster's name on the local network failed: this node holds the name, or does not, as it did, and asks again every "+lanInterval.String(), err)
			} else {
				h.questions.Recovered(struct{}{}, "asking who holds the cluster's name on the local network works again")
				claim = h.take(ctx, ip, holders, claim)
				if h.holds.Load() {
					wait = nameFreeQuestions
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-claim.stoppedOnItsOwn():
			return claim.err
		case <-tick.C():
			wait--
		}
	}
}

// take takes holders, the addresses that answered a question for the name
// asked from ip, and returns this node's claim at ip from now on: claim, its
// claim until now, nil if it had none; withdrawn, which is nil; or a new
// one.
//   - A node that holds the name withdraws its claim if the claim did not
//     answer, as mDNS renamed it, or if another host answered from a higher
//     address, which mDNS gives the name to, and would rename this node's
//     claim for once it heard the other. It says so at Warn, naming the
//     hosts that answered, and waits for the name to come free again.
//   - A node that does not hold the name claims it once nameFreeQuestions
//     questions in a row found no other host. Until then, it says once, at
//     Warn, which hosts answered.
func (h *nameHold) take(ctx context.Context, ip net.IP, holders []net.IP, claim *workRun) *workRun {
	others := slices.DeleteFunc(slices.Clone(holders), ip.Equal)
	if h.holds.Load() {
		renamed := !slices.ContainsFunc(holders, ip.Equal)
		higher := slices.ContainsFunc(others, func(o net.IP) bool { return bytes.Compare(o.To4(), ip.To4()) > 0 })
		if !renamed && !higher {
			return claim
		}
		claim.stop()
		h.holds.Store(false)
		h.quiet, h.warned = 0, len(others) > 0
		why := "its claim no longer answers for the name: mDNS renamed it, as another host claimed the name"
		if !renamed {
			why = "another host answers for the name too, from a higher address, which mDNS gives the name to"
		}
		h.log.Warn("this node withdraws its claim of the cluster's name on the local network: it claims the name again once no other host has answered for it for "+nameFreeAfter.String(),
			"name", discovery.ClusterName, "why", why, "holders", others)
		return nil
	}
	if len(others) > 0 {
		h.quiet = 0
		if !h.warned {
			h.warned = true
			h.log.Warn("another host holds the cluster's name on the local network: this node leads, but leaves the name to it, and claims it once no other host has answered for it for "+nameFreeAfter.String(),
				"name", discovery.ClusterName, "holders", others)
		}
		return nil
	}
	if h.quiet++; h.quiet < nameFreeQuestions {
		return nil
	}
	h.holds.Store(true)
	h.warned = false
	h.log.Info(fmt.Sprintf("no other host answered %d questions in a row for the cluster's name on the local network: this node leads, and claims it", nameFreeQuestions), "name", discovery.ClusterName, "ip", ip)
	return h.claim(ctx, ip)
}

// claim claims the name at ip, until ctx ends or the claim is withdrawn.
func (h *nameHold) claim(ctx context.Context, ip net.IP) *workRun {
	return startWorkRun(ctx, fmt.Sprintf("claiming the cluster's name at %s", ip), func(ctx context.Context) error {
		return h.discovery.AnnounceClusterName(ctx, ip)
	})
}
