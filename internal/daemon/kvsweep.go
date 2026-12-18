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

// kvSweepInterval is how often the leader sweeps the KV (runKVSweep).
const kvSweepInterval = 10 * time.Minute

// runKVSweep sweeps the KV (kvSweep.once) every kvSweepInterval while this
// node leads, over h, the store it holds, until ctx ends. The sweep's
// memory lasts this run alone: a role change ends the run. A sweep that
// fails is logged at Warn when the failures start, or their error changes,
// and the next that works at Info: nothing is lost by one, as the files it
// would have deleted wait for the next. While this node does not lead it
// sweeps nothing: the node that leads sweeps, and a failure logged while
// this node led is closed, at Info.
func (c *Core) runKVSweep(ctx context.Context, h *holding) error {
	tick := c.cfg.Clock.NewTicker(kvSweepInterval)
	defer tick.Stop()
	failures := failurelog.New[struct{}](c.cfg.Log, slog.LevelWarn, "")
	sweep := kvSweep{c: c, s: h.store}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C():
		}
		switch err := sweep.once(ctx); {
		case err == nil:
			failures.Recovered(struct{}{}, "the secret store's sweep works again")
		case errors.Is(err, ErrNotLeader), errors.Is(err, ErrNoLeader):
			failures.Recovered(struct{}{}, "the secret store's sweep stopped: this node does not lead")
		case ctx.Err() == nil: // a sweep cut short because the node stops is no failure
			failures.Failed(struct{}{}, "the secret store's sweep failed", err)
		}
	}
}

// kvSweep is the leader's sweep of the KV, over s, the store this node
// holds, with its memory: the files that no secret record named in its last
// sweep while this node led. It judges a file by its sweeps alone, which
// this node's clock spaces, and never by the file's time, which the clock
// of another node gave it.
type kvSweep struct {
	c       *Core
	s       *store.Store
	unnamed map[string]bool // the files no record named in the last sweep
}

// once deletes each file of the KV that no secret record in s names, and
// that no record named in the last sweep either: the value of a secret
// deleted, or set again, or one whose record was never written after its
// Put. A file that no record names for the first time is kept, until the
// next sweep, as it may be a value whose record is still to be written
// (storeSecretValue). Unless this node leads, it is ErrNotLeader or
// ErrNoLeader, it deletes nothing, and it forgets the files it kept: a node
// that comes to lead deletes nothing in its first sweep. A file gone by the
// time it is deleted is no failure, as another sweep, the last leader's,
// took it; one whose delete fails is kept, for the next sweep to delete.
func (k *kvSweep) once(ctx context.Context) error {
	if err := k.c.checkLeading(); err != nil {
		k.unnamed = nil
		return err
	}
	ids, err := k.c.kv().List(ctx)
	if err != nil {
		return err
	}
	named, err := namedValueIDs(k.s)
	if err != nil {
		return err
	}
	unnamed := map[string]bool{}
	var errs []error
	deleted := 0
	for _, id := range ids {
		switch {
		case named[id]:
		case !k.unnamed[id]:
			unnamed[id] = true
		default:
			switch err := k.c.kv().Delete(ctx, id); {
			case err == nil:
				deleted++
			case !errors.Is(err, errKVNoFile):
				unnamed[id] = true
				errs = append(errs, err)
			}
		}
	}
	k.unnamed = unnamed
	if deleted > 0 {
		k.c.cfg.Log.Info("the secret store's sweep deleted the values no secret names", "files", deleted)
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
