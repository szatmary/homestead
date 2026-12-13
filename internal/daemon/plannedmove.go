package daemon

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/placement"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/workload"
)

// A node leaving loses nothing (the spec's "Synced: mirror mode"): before
// the leader removes a connected node, it moves each Synced container the
// node owns as a planned move, and removes the node only once each has
// started on its new node. The node still runs the container as it moves:
// its storage-client drains its last calls to the nodes connected as the
// container stops there, and the new owner takes what its copy still lacks
// from the leaving node's copy before it starts. For that the leaving node
// must still follow the store, which moves the container, and serve its
// copy: a node that leaves asks the leader for the moves (MoveSyncedOff)
// before it departs (Leave). A move that didn't start in time is still a
// move off the node, which a retry waits for as well (movesOff).

// RemovalMoveTimeout bounds the planned moves a removal, or a
// MoveSyncedOff, makes (moveSyncedOff), all of them together.
const RemovalMoveTimeout = 2 * time.Minute

// moveSyncedOff makes a planned move of each Synced container node id owns,
// if id is connected (see above), and returns once each container moving
// off id (movesOff) has started on its new node, by that node's state of
// it, within RemovalMoveTimeout or until ctx ends. A container no other
// node can take, or one that doesn't start in time, is a
// *join.NotMovedError, naming it; what moved stays where it went. A node
// that isn't connected moves nothing here: its containers move as from a
// node gone, once it is removed.
func (c *Core) moveSyncedOff(ctx context.Context, id uuid.UUID) error {
	moving, err := c.movesOff(id)
	if err != nil || len(moving) == 0 {
		return err
	}
	ctx, cancel := c.withTimeout(ctx, RemovalMoveTimeout)
	defer cancel()
	tick := c.cfg.Clock.NewTicker(membership.Interval)
	defer tick.Stop()
	for {
		maps.DeleteFunc(moving, func(name string, to uuid.UUID) bool { return c.runsOn(to, name) })
		if len(moving) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			if cause := context.Cause(ctx); !errors.Is(cause, errTimedOut) {
				return cause
			}
			var words []string
			for _, name := range slices.Sorted(maps.Keys(moving)) {
				words = append(words, name+" didn't start on "+c.nodeLabel(moving[name]))
			}
			return &join.NotMovedError{Words: strings.Join(words, ", ")}
		case <-tick.C():
		}
	}
}

// movesOff returns each Synced container moving off node id, if id is
// connected, with the node it moves to, by name: each id owns, by its
// synced record, which it takes off id in one placement pass; and each an
// earlier move took off id whose new owner hasn't started as owner
// (startedAsOwner), as when that move didn't start in time. Its record
// names id as previous, and the new owner may still be taking id's calls,
// so the move isn't done. One that no other node can take is a
// *join.NotMovedError, naming it.
func (c *Core) movesOff(id uuid.UUID) (map[string]uuid.UUID, error) {
	all, err := records.SyncedAll(c.Store())
	if err != nil {
		return nil, fmt.Errorf("daemon: load the synced records: %w", err)
	}
	if !slices.ContainsFunc(all, func(r records.Synced) bool { return r.Owner == id || r.Previous == id }) {
		return nil, nil
	}
	c.placeMu.Lock()
	defer c.placeMu.Unlock()
	in, err := c.readPlacementInput()
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(in.nodes, func(n placement.Node) bool { return n.ID == id && n.Connected }) {
		return nil, nil
	}
	moving := map[string]uuid.UUID{}
	var owned []string
	for _, w := range in.workloads {
		r, ok := in.synced[w.Name]
		if !ok || len(w.Synced) == 0 {
			continue
		}
		switch {
		case r.Owner == id:
			owned = append(owned, w.Name)
		case r.Previous == id && !startedAsOwner(r, in.positions):
			moving[w.Name] = r.Owner
		}
	}
	if len(owned) == 0 {
		return moving, nil
	}
	decisions, err := c.placeAll(in, moveOff{names: owned, from: id})
	if err != nil {
		return nil, err
	}
	var stuck []string
	for _, name := range owned {
		d := decisions[name]
		if len(d.Nodes) != 1 || d.Nodes[0] == id {
			stuck = append(stuck, name+" didn't move")
			continue
		}
		moving[name] = d.Nodes[0]
	}
	if len(stuck) > 0 {
		return nil, &join.NotMovedError{Words: strings.Join(stuck, ", ")}
	}
	return moving, nil
}

// runsOn reports whether node runs the container name: by this node's own
// state of it, or by a peer's latest heartbeat.
func (c *Core) runsOn(node uuid.UUID, name string) bool {
	var statuses []workload.Status
	if node == c.id.ID {
		statuses = c.reconciler.Statuses()
	} else if p, heard := c.table.Peer(node); heard {
		statuses = p.Workloads
	}
	return slices.ContainsFunc(statuses, func(s workload.Status) bool { return s.Name == name && s.State == workload.StateRunning })
}
