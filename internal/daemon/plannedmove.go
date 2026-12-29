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
)

// A node leaving loses nothing (the spec's "Synced: mirror mode"): before the
// leader removes a connected node, it moves the charge of each container with
// Cluster folders whose copy in charge is the node's to another copy, as a
// planned move, and removes the node only once each new copy in charge has
// started in charge. The new copy in charge takes what its copy still lacks
// from the node's before it opens, and the containers' calls wait for it
// meanwhile. For that the leaving node must still follow the store, which moves
// the charge, and run its services: a node that leaves asks the leader for the
// moves (MoveClusterFoldersOff) before it departs (Leave). A move that didn't
// finish in time is still a move off the node, which a retry waits for as well
// (movesOff). The containers themselves move off the node as from any node
// removed: their folders don't stay with it. The system folders move as a
// container's Cluster folders do (clusterFoldersHolders).

// RemovalMoveTimeout bounds the planned moves a removal, or a
// MoveClusterFoldersOff, makes (moveClusterFoldersOff), all of them together.
const RemovalMoveTimeout = 2 * time.Minute

// moveClusterFoldersOff moves the charge of each container with Cluster folders
// whose copy in charge is node id's off it, if id is connected (see above), and
// returns once each container whose charge moves off id (movesOff) has a copy
// in charge elsewhere that started in charge (dropMoved), within
// RemovalMoveTimeout or until ctx ends. A container no other copy can take
// charge of, or one whose new copy in charge doesn't start in time, is a
// *join.NotMovedError, naming it; what moved stays where it went. A node that
// isn't connected moves nothing here: the charge moves off it as from a node
// gone, once it is removed.
func (c *Core) moveClusterFoldersOff(ctx context.Context, id uuid.UUID) error {
	moving, err := c.movesOff(id)
	if err != nil || len(moving) == 0 {
		return err
	}
	ctx, cancel := c.withTimeout(ctx, RemovalMoveTimeout)
	defer cancel()
	tick := c.cfg.Clock.NewTicker(membership.Interval)
	defer tick.Stop()
	for {
		if err := c.dropMoved(id, moving); err != nil {
			return err
		}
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

// movesOff returns each container with Cluster folders whose charge moves off
// node id, if id is connected, with the node whose copy it moves to, by name:
// each whose copy in charge is id's, by its cluster-folders record, whose
// charge it moves in one placement pass; and each an earlier move took off id
// whose new copy in charge hasn't started in charge (startedInCharge), as when
// that move didn't finish in time. Its record names id as previous, and the new
// copy in charge may still be taking id's calls, so the move isn't done. One
// that no other copy can take charge of is a *join.NotMovedError, naming it.
func (c *Core) movesOff(id uuid.UUID) (map[string]uuid.UUID, error) {
	all, err := records.ClusterFoldersAll(c.Store())
	if err != nil {
		return nil, fmt.Errorf("daemon: load the cluster-folders records: %w", err)
	}
	if !slices.ContainsFunc(all, func(r records.ClusterFolders) bool { return r.Owner == id || r.Previous == id }) {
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
	for _, w := range clusterFoldersHolders(in.workloads) {
		r, ok := in.clusterFolders[w.Name]
		if !ok || len(w.Cluster) == 0 {
			continue
		}
		switch {
		case r.Owner == id:
			owned = append(owned, w.Name)
		case r.Previous == id && !startedInCharge(r, in.positions):
			moving[w.Name] = r.Owner
		}
	}
	if len(owned) == 0 {
		return moving, nil
	}
	_, charges, err := c.placeAll(in, moveOff{}, moveOff{names: owned, from: id})
	if err != nil {
		return nil, err
	}
	var stuck []string
	for _, name := range owned {
		to, ok := charges[name]
		if !ok || to == id {
			stuck = append(stuck, movedName(name)+" didn't move")
			continue
		}
		moving[name] = to
	}
	if len(stuck) > 0 {
		return nil, &join.NotMovedError{Words: strings.Join(stuck, ", ")}
	}
	return moving, nil
}

// movedName is what a refused move calls the holder of Cluster folders
// named name: a container by its name; a system folder, whose name no
// container may take, by its words (records.SystemFolder).
func movedName(name string) string {
	if f, ok := records.SystemFolderNamed(name); ok {
		return f.Words
	}
	return name
}

// dropMoved drops from moving each container whose charge has moved off
// node id: its cluster-folders record names a copy in charge other than id's that
// started in charge, by the copies' latest positions (startedInCharge), or
// it has none, its container gone.
func (c *Core) dropMoved(id uuid.UUID, moving map[string]uuid.UUID) error {
	s := c.Store()
	all, err := records.ClusterFoldersAll(s)
	if err != nil {
		return fmt.Errorf("daemon: load the cluster-folders records: %w", err)
	}
	copies, err := leaderEligible(s)
	if err != nil {
		return err
	}
	positions := c.copyPositions(copies)
	maps.DeleteFunc(moving, func(name string, _ uuid.UUID) bool {
		i := slices.IndexFunc(all, func(r records.ClusterFolders) bool { return r.Name == name })
		return i < 0 || all[i].Owner != id && startedInCharge(all[i], positions)
	})
	return nil
}
