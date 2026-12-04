package daemon

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/secrets"
)

// housekeepingInterval is how often the leader runs wrap housekeeping when
// no store change sets it off.
const housekeepingInterval = 60 * time.Second

// housekeep keeps the key wraps in the store in step with the leader-eligible
// nodes (secrets.Housekeeper, spec §8) while this node leads, until ctx ends.
// It runs housekeeping when this node begins leading, after every store
// change to a node record or a key wrap (wakeHousekeeping), and every
// housekeepingInterval. It runs none while this node does not lead: the
// node that leads runs its own. Nothing announces that this node begins
// leading, as when its probation passes, so it looks every
// membership.Interval, as the replicator does.
//
// Runs never overlap. A run covers every change announced before it starts,
// so a change announced during a run calls for one more run, after it.
func (c *Core) housekeep(ctx context.Context) error {
	hk := newHousekeeping(c)
	look := c.cfg.Clock.NewTicker(membership.Interval)
	defer look.Stop()
	interval := c.cfg.Clock.NewTicker(housekeepingInterval)
	defer interval.Stop()

	led := false // whether this node led when it last looked
	due := false // whether a store change or the interval calls for a run
	for {
		leading := c.IsLeader()
		if leading && (due || !led) {
			leading = hk.run(ctx)
		}
		led = leading
		select {
		case <-ctx.Done():
			return nil
		case <-c.housekeepingDue:
			due = true
		case <-interval.C():
			due = true
		case <-look.C():
			due = false
		}
	}
}

// housekeeping is housekeep's state. Only housekeep's goroutine touches it.
type housekeeping struct {
	core     *Core
	h        *secrets.Housekeeper
	failures *failureLog[struct{}] // of the runs
}

// newHousekeeping returns c's housekeeping, whose Housekeeper writes through
// c's own write path, Write and Delete.
func newHousekeeping(c *Core) *housekeeping {
	return &housekeeping{
		core:     c,
		h:        &secrets.Housekeeper{Store: c.store, Keyring: c.keyring, Cluster: c.fingerprint, Write: c.Write, Delete: c.Delete},
		failures: newFailureLog[struct{}](c.cfg.Log, slog.LevelError, ""),
	}
}

// run runs the Housekeeper once, covering every change announced so far. A
// failing run is logged at Error when the failures start, or their error
// changes, and the next run that works at Info. A run cut short because this
// node no longer leads is no failure, but housekeeping stopping as it should:
// run returns false then, and true otherwise.
func (hk *housekeeping) run(ctx context.Context) (leading bool) {
	select {
	case <-hk.core.housekeepingDue: // this run covers the change it announced
	default:
	}
	err := hk.h.Run(ctx)
	switch {
	case err == nil:
		hk.failures.recovered(struct{}{}, "wrap housekeeping works again")
	case errors.Is(err, ErrNotLeader), errors.Is(err, ErrNoLeader):
		return false
	case ctx.Err() == nil: // a run cut short because the node stops is no failure either
		hk.failures.failed(struct{}{}, "wrap housekeeping failed", err)
	}
	return true
}

// wakeHousekeeping tells housekeep that a store change calls for a run,
// unless a run is called for already.
func (c *Core) wakeHousekeeping() {
	select {
	case c.housekeepingDue <- struct{}{}:
	default: // a run is called for already
	}
}
