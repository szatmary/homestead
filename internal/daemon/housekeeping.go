package daemon

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/secrets"
)

// housekeepingInterval is how often the leader runs every housekeeping job
// when nothing else sets them off.
const housekeepingInterval = 60 * time.Second

// housekeep runs the leader's housekeeping jobs, over h, the store this node
// holds, while this node leads, until ctx ends:
//   - wrap housekeeping keeps the key wraps in the store in step with the
//     leader-eligible nodes (secrets.Housekeeper, spec §8);
//   - pending-join expiry deletes each pending join an hour old
//     (join.Server.ExpirePending, spec §11);
//   - session sweep deletes the record of each session that has expired
//     (auth.Service.SweepSessions, spec §15);
//   - removed-node trim trims each REMOVED record written before removal
//     trimmed records (Core.trimOldRemoved, spec §5.5);
//   - stranded shares deletes each share that stays on a node that is gone
//     (Core.deleteStrandedShares);
//   - SSH host key makes the cluster's, if there is none
//     (Core.makeSSHHostKey);
//   - data level records the data level each member reports, and raises the
//     cluster's once every one reports a higher (Core.keepLevel).
//
// It runs every job when this node begins leading and every
// housekeepingInterval, and wrap housekeeping and data level after every store
// change to a node record, a key wrap or the update's record, too
// (wakeHousekeeping). It runs none
// while this node does not lead: the node that leads runs its own, and a
// failure a job logged while this node led is closed (stopped). Nothing
// announces that this node begins leading, as when its probation passes, so it
// looks every membership.Interval, as the replicator does.
//
// Rounds never overlap. A round covers every change announced before it
// starts, so a change announced during a round calls for one more, after it.
func (c *Core) housekeep(ctx context.Context, h *holding) error {
	return newHousekeeping(c, h).run(ctx)
}

// run is housekeep, with hk's jobs.
func (hk *housekeeping) run(ctx context.Context) error {
	c := hk.core
	look := c.cfg.Clock.NewTicker(membership.Interval)
	defer look.Stop()
	interval := c.cfg.Clock.NewTicker(housekeepingInterval)
	defer interval.Stop()

	led := false     // whether this node led when it last looked
	changed := false // whether a store change calls for a round
	timed := false   // whether the interval calls for a round
	for {
		leading := c.IsLeader()
		if leading && (!led || timed || changed) {
			leading = hk.round(ctx, !led || timed)
		}
		if !leading {
			hk.stopped()
		}
		led, changed, timed = leading, false, false
		select {
		case <-ctx.Done():
			return nil
		case <-c.housekeepingDue:
			changed = true
		case <-interval.C():
			timed = true
		case <-look.C():
		}
	}
}

// housekeeping is housekeep's jobs. Only housekeep's goroutine runs them.
type housekeeping struct {
	core *Core
	jobs []*housekeepingJob
}

// housekeepingJob is one job of housekeeping.
type housekeepingJob struct {
	name string // in its log lines
	// onStoreChange is whether a store change that wakes housekeeping sets
	// the job off, beside the interval and the start of a lead.
	onStoreChange bool
	run           func(ctx context.Context) error
	failures      *failurelog.Log[struct{}] // of its runs
}

// newHousekeeping returns the housekeeping of c, which holds h. Its jobs
// write through c's own write path: Write, Delete, UpdateNode and
// amendNode.
func newHousekeeping(c *Core, h *holding) *housekeeping {
	wraps := &secrets.Housekeeper{Store: h.store, Keyring: h.keyring, Cluster: c.fingerprint, Write: c.Write, Delete: c.Delete}
	return &housekeeping{core: c, jobs: []*housekeepingJob{
		c.newHousekeepingJob("wrap housekeeping", true, wraps.Run),
		c.newHousekeepingJob("pending-join expiry", false, func(context.Context) error { return c.joins.ExpirePending(c.cfg.Clock.Now()) }),
		c.newHousekeepingJob("session sweep", false, func(context.Context) error { return c.auth.SweepSessions() }),
		c.newHousekeepingJob("removed-node trim", false, func(context.Context) error { return c.trimOldRemoved(h.store) }),
		c.newHousekeepingJob("stranded shares", false, func(context.Context) error { return c.deleteStrandedShares(h.store) }),
		c.newHousekeepingJob("SSH host key", false, func(context.Context) error { return c.makeSSHHostKey(h) }),
		c.newHousekeepingJob("data level", true, func(context.Context) error { return c.keepLevel(h.store) }),
	}}
}

// newHousekeepingJob returns the job name, which run runs, and which a store
// change sets off if onStoreChange is true. Its failures are logged to c's
// log.
func (c *Core) newHousekeepingJob(name string, onStoreChange bool, run func(context.Context) error) *housekeepingJob {
	return &housekeepingJob{name: name, onStoreChange: onStoreChange, run: run, failures: failurelog.New[struct{}](c.cfg.Log, slog.LevelError, "")}
}

// round runs, in turn, every job if all is true, and otherwise the jobs a
// store change sets off. A round covers every change announced so far. It
// returns false if a job was cut short because this node no longer leads,
// which ends the round, and true otherwise.
func (hk *housekeeping) round(ctx context.Context, all bool) (leading bool) {
	select {
	case <-hk.core.housekeepingDue: // this round covers the change it announced
	default:
	}
	for _, j := range hk.jobs {
		if (all || j.onStoreChange) && !j.runOnce(ctx) {
			return false
		}
	}
	return true
}

// stopped closes, at Info, the failure of every job whose last run failed:
// this node does not lead, so the job no longer runs here.
func (hk *housekeeping) stopped() {
	for _, j := range hk.jobs {
		j.failures.Recovered(struct{}{}, j.name+" stopped: this node does not lead")
	}
}

// runOnce runs the job once. A failing run is logged at Error when the
// failures start, or their error changes, and the next run that works at
// Info. A run cut short because this node no longer leads is no failure, but
// the job stopping as it should: runOnce returns false then, and true
// otherwise.
func (j *housekeepingJob) runOnce(ctx context.Context) (leading bool) {
	err := j.run(ctx)
	switch {
	case err == nil:
		j.failures.Recovered(struct{}{}, j.name+" works again")
	case errors.Is(err, ErrNotLeader), errors.Is(err, ErrNoLeader):
		return false
	case ctx.Err() == nil: // a run cut short because the node stops is no failure either
		j.failures.Failed(struct{}{}, j.name+" failed", err)
	}
	return true
}

// wakeHousekeeping tells housekeep that a store change calls for a round,
// unless one is called for already.
func (c *Core) wakeHousekeeping() { wake(c.housekeepingDue) }
