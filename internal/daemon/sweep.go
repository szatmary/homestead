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
)

// sweepInterval is how often the leader sweeps the KV, and the kept logs
// (sweep.run).
const sweepInterval = 10 * time.Minute

// sweep is the leader's sweep of what the services keep for the cluster's
// records, each thing by its key, a K, with its memory: the things that no
// record named in its last sweep while this node led. The memory lasts as
// long as the sweep, which a role change ends.
type sweep[K comparable] struct {
	c    *Core
	what string // the sweep, in the log's words
	of   string // what it deletes, in the log's words
	// list returns the key of each thing kept.
	list func(context.Context) ([]K, error)
	// named reads the records, and returns whether they name a key.
	named func() (func(K) bool, error)
	// delete deletes a thing, and returns whether it was there still.
	delete  func(context.Context, K) (bool, error)
	unnamed map[K]bool // the things no record named in the last sweep
}

// run sweeps (once) every sweepInterval, until ctx ends. A sweep that fails,
// or waits for a node that holds the store, is logged at Warn when the
// failures start, or their error changes, and the next that works at Info:
// nothing is lost by one, as what it would have deleted waits for the next.
// While this node does not lead it sweeps nothing: the node that leads
// sweeps, and a failure logged while this node led is closed, at Info.
func (s *sweep[K]) run(ctx context.Context) error {
	tick := s.c.cfg.Clock.NewTicker(sweepInterval)
	defer tick.Stop()
	failures := failurelog.New[struct{}](s.c.cfg.Log, slog.LevelWarn, "")
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C():
		}
		switch err := s.once(ctx); {
		case err == nil:
			failures.Recovered(struct{}{}, s.what+" works again")
		case errors.Is(err, ErrNotLeader), errors.Is(err, ErrNoLeader):
			failures.Recovered(struct{}{}, s.what+" stopped: this node does not lead")
		case errors.Is(err, errStoreNodesAway):
			failures.Failed(struct{}{}, s.what+" waits: it deletes nothing while a node that holds the store is away", err)
		case ctx.Err() == nil: // a sweep cut short because the node stops is no failure
			failures.Failed(struct{}{}, s.what+" failed", err)
		}
	}
}

// once deletes each thing that no record names, and that no record named in
// the last sweep either. One that no record names for the first time is kept
// until the next sweep, as its record may be still to come: from the node
// that wrote it, or from the other side of a split that has just healed.
// Unless this node leads, it is ErrNotLeader or ErrNoLeader, it deletes
// nothing, and it forgets the things it kept: a node that comes to lead
// deletes nothing in its first sweep. So it is, wrapping errStoreNodesAway,
// while a node that holds the store isn't one this node keeps its store in
// step with (storeNodesAway): the records it wrote, as a leader that crashed
// before they reached the others, or the other side of a split, may be still
// to come. A thing whose delete fails is kept, for the next sweep to delete.
func (s *sweep[K]) once(ctx context.Context) error {
	if err := s.c.checkLeading(); err != nil {
		s.unnamed = nil
		return err
	}
	if away := s.c.storeNodesAway(); len(away) > 0 {
		s.unnamed = nil
		return fmt.Errorf("%w: %v", errStoreNodesAway, away)
	}
	keys, err := s.list(ctx)
	if err != nil {
		return err
	}
	// Read after the list: a thing whose record is written first has it by
	// now.
	named, err := s.named()
	if err != nil {
		return err
	}
	unnamed := map[K]bool{}
	var errs []error
	deleted := 0
	for _, key := range keys {
		switch {
		case named(key):
		case !s.unnamed[key]:
			unnamed[key] = true
		default:
			there, err := s.delete(ctx, key)
			if err != nil {
				unnamed[key] = true
				errs = append(errs, err)
			}
			if there {
				deleted++
			}
		}
	}
	s.unnamed = unnamed
	if deleted > 0 {
		s.c.cfg.Log.Info(s.what+" deleted "+s.of, "count", deleted)
	}
	return errors.Join(errs...)
}

// errStoreNodesAway is wrapped by the error of a sweep that waits for the
// nodes that hold the store and are away (sweep.once).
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
