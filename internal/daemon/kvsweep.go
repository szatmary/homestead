package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// sweepInterval is how often the leader sweeps the KV, and the kept logs
// (runSweep).
const sweepInterval = 10 * time.Minute

// runKVSweep sweeps the KV (kvSweep.once) as runSweep does, over h, the
// store this node holds. The sweep's memory lasts this run alone: a role
// change ends the run.
func (c *Core) runKVSweep(ctx context.Context, h *holding) error {
	sweep := kvSweep{c: c, s: h.store}
	return c.runSweep(ctx, "the secret store's sweep", sweep.once)
}

// runSweep calls once, the sweep that what names, every sweepInterval, until
// ctx ends. A sweep that fails, or waits for a node that holds the store, is
// logged at Warn when the failures start, or their error changes, and the
// next that works at Info: nothing is lost by one, as what it would have
// deleted waits for the next. While this node does not lead once sweeps
// nothing: the node that leads sweeps, and a failure logged while this node
// led is closed, at Info.
func (c *Core) runSweep(ctx context.Context, what string, once func(context.Context) error) error {
	tick := c.cfg.Clock.NewTicker(sweepInterval)
	defer tick.Stop()
	failures := failurelog.New[struct{}](c.cfg.Log, slog.LevelWarn, "")
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C():
		}
		switch err := once(ctx); {
		case err == nil:
			failures.Recovered(struct{}{}, what+" works again")
		case errors.Is(err, ErrNotLeader), errors.Is(err, ErrNoLeader):
			failures.Recovered(struct{}{}, what+" stopped: this node does not lead")
		case errors.Is(err, errStoreNodesAway):
			failures.Failed(struct{}{}, what+" waits: it deletes nothing while a node that holds the store is away", err)
		case ctx.Err() == nil: // a sweep cut short because the node stops is no failure
			failures.Failed(struct{}{}, what+" failed", err)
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
// that comes to lead deletes nothing in its first sweep. So it is, wrapping
// errStoreNodesAway, while a node that holds the store isn't one this node
// keeps its store in step with (storeNodesAway): the records of the values
// it wrote, as a leader that crashed before they reached the others, or the
// other side of a split, may be still to come. A file gone by the time it
// is deleted is no failure, as another sweep, the last leader's, took it;
// one whose delete fails is kept, for the next sweep to delete.
func (k *kvSweep) once(ctx context.Context) error {
	if err := k.c.checkLeading(); err != nil {
		k.unnamed = nil
		return err
	}
	if away := k.c.storeNodesAway(); len(away) > 0 {
		k.unnamed = nil
		return fmt.Errorf("%w: %v", errStoreNodesAway, away)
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

// errStoreNodesAway is wrapped by the error of a sweep that waits for the
// nodes that hold the store and are away (kvSweep.once).
var errStoreNodesAway = errors.New("daemon: the sweep waits for the nodes that hold the store and are away")

// storeNodesAway returns the nodes, but this one, that the member view
// ranks, and so hold the store, and that this node doesn't keep its store
// in step with now (membership.Table.StorePeers): away, or skewed. They are
// in order of UUID.
func (c *Core) storeNodesAway() []uuid.UUID {
	inStep := c.table.StorePeers()
	var away []uuid.UUID
	for _, m := range c.view.approvedPeers() {
		if c.view.ranked(m.id) && !slices.Contains(inStep, m.id) {
			away = append(away, m.id)
		}
	}
	slices.SortFunc(away, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	return away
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
