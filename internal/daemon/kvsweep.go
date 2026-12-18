package daemon

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

const (
	// kvSweepInterval is how often the leader sweeps the KV (runKVSweep).
	kvSweepInterval = 10 * time.Minute
	// kvSweepAge is how old a file of the KV that no secret record names
	// must be for a sweep to delete it: a newer one may be a value whose
	// record is still to be written, after its Put (storeSecretValue).
	kvSweepAge = 10 * time.Minute
)

// runKVSweep sweeps the KV (sweepKV) every kvSweepInterval while this node
// leads, over h, the store it holds, until ctx ends. A sweep that fails is
// logged at Warn when the failures start, or their error changes, and the
// next that works at Info: nothing is lost by one, as the files it would
// have deleted wait for the next. While this node does not lead it sweeps
// nothing: the node that leads sweeps, and a failure logged while this node
// led is closed, at Info.
func (c *Core) runKVSweep(ctx context.Context, h *holding) error {
	tick := c.cfg.Clock.NewTicker(kvSweepInterval)
	defer tick.Stop()
	failures := failurelog.New[struct{}](c.cfg.Log, slog.LevelWarn, "")
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C():
		}
		switch err := c.sweepKV(ctx, h.store); {
		case err == nil:
			failures.Recovered(struct{}{}, "the secret store's sweep works again")
		case errors.Is(err, ErrNotLeader), errors.Is(err, ErrNoLeader):
			failures.Recovered(struct{}{}, "the secret store's sweep stopped: this node does not lead")
		case ctx.Err() == nil: // a sweep cut short because the node stops is no failure
			failures.Failed(struct{}{}, "the secret store's sweep failed", err)
		}
	}
}

// sweepKV deletes each file of the KV that no secret record in s names,
// and that is older than kvSweepAge by this node's clock: the value of a
// secret deleted, or set again, or one whose record was never written
// after its Put. It is ErrNotLeader or ErrNoLeader, and deletes nothing,
// unless this node leads. A file gone by the time it is deleted is no
// failure: another sweep, as the last leader's, took it.
func (c *Core) sweepKV(ctx context.Context, s *store.Store) error {
	if err := c.checkLeading(); err != nil {
		return err
	}
	files, err := c.kv().List(ctx)
	if err != nil {
		return err
	}
	named, err := namedValueIDs(s)
	if err != nil {
		return err
	}
	now := c.cfg.Clock.Now()
	var errs []error
	deleted := 0
	for _, f := range files {
		if named[f.ID] || now.Sub(f.Modified) <= kvSweepAge {
			continue
		}
		switch err := c.kv().Delete(ctx, f.ID); {
		case err == nil:
			deleted++
		case !errors.Is(err, errKVNoFile):
			errs = append(errs, err)
		}
	}
	if deleted > 0 {
		c.cfg.Log.Info("the secret store's sweep deleted the values no secret names", "files", deleted)
	}
	return errors.Join(errs...)
}

// namedValueIDs returns the value ID that each secret record in s holds.
func namedValueIDs(s *store.Store) (map[string]bool, error) {
	recs, err := s.List(store.KindSecret)
	if err != nil {
		return nil, err
	}
	named := make(map[string]bool, len(recs))
	for _, r := range recs {
		rec, err := records.CheckedSecret(r)
		if err != nil {
			return nil, err
		}
		if id := rec.GetValueId(); id != "" {
			named[id] = true
		}
	}
	return named, nil
}
