package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/placement"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/store"
)

// The leader places each container (spec §5.2–§5.5): it decides which nodes
// run its copies (placement.Place), and writes the decision to the
// container's assignment record, by which each node runs what is assigned to
// it (workloads.go). Only the leader writes assignment records: each pass
// writes through this node's write path, which refuses a node that does not
// lead.

// PlatformReader reads the platforms an image is published for from its
// registry: a *registry.Client, or a test's own.
type PlatformReader interface {
	Platforms(ctx context.Context, image string) ([]registry.Platform, error)
}

const (
	// platformsTimeout bounds one read of an image's platforms. A pass reads
	// them itself, one at a time (controller's ruling), so a registry that
	// does not answer holds a pass up no longer.
	platformsTimeout = 30 * time.Second
	// platformsRefresh is how long after a read that worked an image is read
	// again (spec §5.3).
	platformsRefresh = 24 * time.Hour
	// platformsRetry is how long after a read that failed an image is read
	// again (spec §5.3).
	platformsRetry = 10 * time.Minute
)

// runPlacer runs the placer's passes (placeOnce) until ctx ends: one at
// once, then one after each store change to a workload, node or assignment
// record (wakePlacer), after each change of the Table, which brings a node's
// connection (membership.Table.OnChange), and every membership.Interval,
// which brings what the Table does not announce: the Doctor's results in the
// heartbeats, and the time a node has been disconnected (spec §5.4). A pass
// on a node that does not lead does nothing.
//
// Passes never overlap. Each answers every wake-up and tick before it
// starts: those that come while it runs ask for one pass more, not one each.
func (c *Core) runPlacer(ctx context.Context) error {
	tick := c.cfg.Clock.NewTicker(membership.Interval)
	defer tick.Stop()
	for {
		changed := c.table.OnChange() // before the pass: a change during it calls for another
		select {
		case <-c.placerDue:
		default:
		}
		select {
		case <-tick.C():
		default:
		}
		c.placeOnce(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-c.placerDue:
		case <-changed:
		case <-tick.C():
		}
	}
}

// placeOnce runs one pass (place). A pass that fails is logged at Error when
// the failures start, or their error changes, and the next that works at
// Info. A pass on a node that does not lead, or whose write finds that it no
// longer does, is no failure: the node that leads places the containers, and
// a failure logged while this node led is closed, at Info. Nor is a pass cut
// short as ctx ends.
func (c *Core) placeOnce(ctx context.Context) {
	err := c.place(ctx)
	switch {
	case err == nil:
		c.placements.Recovered(struct{}{}, "placement works again")
	case errors.Is(err, ErrNotLeader), errors.Is(err, ErrNoLeader):
		c.placements.Recovered(struct{}{}, "placement stopped: this node does not lead")
	case ctx.Err() == nil:
		c.placements.Failed(struct{}{}, "placement failed", err)
	}
}

// wakePlacer tells the placer that a store change calls for a pass, unless
// one is called for already.
func (c *Core) wakePlacer() { wake(c.placerDue) }

// place runs one pass (placeAll), if this node leads, and is ErrNotLeader or
// ErrNoLeader otherwise.
func (c *Core) place(ctx context.Context) error {
	c.placeMu.Lock()
	defer c.placeMu.Unlock()
	in, err := c.readPlacementInput()
	if err != nil {
		return err
	}
	_, err = c.placeAll(ctx, in, moveOff{})
	return err
}

// MoveCopy takes the copy of the container name off node from, and places it
// on another node by the rule of spec §5.2, from left out; from removes its
// copy when it is back (spec §5.4). It is for a copy that waits for its node:
// the container has Failover=stay, from runs a copy of it, and from is
// disconnected. Anything else is FailedPrecondition, saying why, and so is a
// copy that no other node can take, with each node's reason; a container
// that does not exist is NotFound. A node that does not lead is ErrNotLeader
// or ErrNoLeader, and moves nothing.
//
// Move is one pass with the copy left off its node. Nothing of it is kept:
// later passes keep the copy where it went, as they keep every assigned node
// (placement.Place).
func (c *Core) MoveCopy(ctx context.Context, name string, from uuid.UUID) error {
	c.requireMember("MoveCopy")
	c.placeMu.Lock()
	defer c.placeMu.Unlock()
	in, err := c.readPlacementInput()
	if err != nil {
		return err
	}
	if err := c.checkMove(in, name, from); err != nil {
		return err
	}
	decisions, err := c.placeAll(ctx, in, moveOff{name: name, from: from})
	if err != nil {
		return err
	}
	if d := decisions[name]; slices.Contains(d.Nodes, from) {
		return connect.NewError(connect.CodeFailedPrecondition, c.cannotMove(name, from, d.Unplaced))
	}
	return nil
}

// checkMove returns nil if Move may take the copy of the container name off
// node from, as MoveCopy states, and why not otherwise. A node that is no
// longer approved is not connected.
func (c *Core) checkMove(in placementInput, name string, from uuid.UUID) error {
	i := slices.IndexFunc(in.workloads, func(w records.Workload) bool { return w.Name == name })
	if i < 0 {
		return connect.Errorf(connect.CodeNotFound, "no container is called %s", name)
	}
	p := in.workloads[i].Placement
	switch {
	case p.All:
		return connect.Errorf(connect.CodeFailedPrecondition, "%s runs on every node that can run it (Copies=all): it has no copy to move", name)
	case p.Failover == quadlet.FailoverMove:
		return connect.Errorf(connect.CodeFailedPrecondition, "%s has Failover=move: its copy moves on its own once its node has been disconnected for %v", name, placement.MoveAfter)
	case !slices.Contains(in.assignments[name].Nodes, from):
		return connect.Errorf(connect.CodeFailedPrecondition, "%s runs no copy of %s", c.nodeLabel(from), name)
	}
	if n := slices.IndexFunc(in.nodes, func(n placement.Node) bool { return n.ID == from }); n >= 0 && in.nodes[n].Connected {
		return connect.Errorf(connect.CodeFailedPrecondition, "%s is connected: Move takes a copy only off a node that is disconnected", c.nodeLabel(from))
	}
	return nil
}

// cannotMove says that no node but from can take the copy of the container
// name, with the reason unplaced gives for each other node, in node-ID order.
func (c *Core) cannotMove(name string, from uuid.UUID, unplaced map[uuid.UUID]string) string {
	msg := fmt.Sprintf("no other node can take %s's copy from %s", name, c.nodeLabel(from))
	var reasons []string
	for _, id := range sortedIDs(unplaced) {
		reasons = append(reasons, c.nodeLabel(id)+": "+unplaced[id])
	}
	if len(reasons) > 0 {
		msg += ": " + strings.Join(reasons, "; ")
	}
	return msg
}

// nodeLabel names node id in a message: by its name in the member view, or by
// its ID where the view has none, as for a node that is no member.
func (c *Core) nodeLabel(id uuid.UUID) string {
	if name := c.nameOf(id); name != "" {
		return name
	}
	return "node " + id.String()
}

// placementInput is what a pass places from, read at one moment.
type placementInput struct {
	workloads   []records.Workload            // every container, by name
	assignments map[string]records.Assignment // the assignment record of each container that has one, and of any that is gone, by name
	nodes       []placement.Node              // the approved nodes (placementNodes)
	removed     map[uuid.UUID]bool            // the IDs of the REMOVED nodes
}

// readPlacementInput returns what a pass places from now, if this node leads,
// and ErrNotLeader or ErrNoLeader otherwise, having read nothing; placeMu
// must be held. It notes when this node began leading (leadingSince): at the
// first pass that finds it leading since the last that found it not.
func (c *Core) readPlacementInput() (placementInput, error) {
	if err := c.checkLeading(); err != nil {
		c.leadingSince = time.Time{}
		return placementInput{}, err
	}
	now := c.cfg.Clock.Now()
	if c.leadingSince.IsZero() {
		c.leadingSince = now
	}
	s := c.Store()
	ws, err := records.Workloads(s)
	if err != nil {
		return placementInput{}, fmt.Errorf("daemon: load the workload records: %w", err)
	}
	as, err := records.Assignments(s)
	if err != nil {
		return placementInput{}, fmt.Errorf("daemon: load the assignment records: %w", err)
	}
	assignments := make(map[string]records.Assignment, len(as))
	for _, a := range as {
		assignments[a.Name] = a
	}
	nodes, removed, err := c.placementNodes(s, now)
	if err != nil {
		return placementInput{}, err
	}
	return placementInput{workloads: ws, assignments: assignments, nodes: nodes, removed: removed}, nil
}

// placementNodes returns the approved nodes of the node records in s, as
// Place takes them at now, and the IDs of the REMOVED ones (spec §5.5):
//   - this node is connected, and blocked by the Doctor's latest checks;
//   - a peer is connected while the Table counts it so, and blocked by the
//     checks of its latest heartbeat;
//   - a peer that is not connected has been disconnected since its latest
//     heartbeat arrived, or, if none has since this process started, since
//     this node began leading (controller's ruling).
//
// An approved node whose facts name no OS or CPU type is an error naming it:
// a node's approval follows its join, which carries the machine's facts.
// placeMu must be held.
func (c *Core) placementNodes(s *store.Store, now time.Time) ([]placement.Node, map[uuid.UUID]bool, error) {
	recs, err := records.Nodes(s)
	if err != nil {
		return nil, nil, fmt.Errorf("daemon: load the node records: %w", err)
	}
	connected := map[uuid.UUID]membership.Peer{}
	for _, p := range c.table.Connected() {
		connected[p.From] = p
	}
	var nodes []placement.Node
	removed := map[uuid.UUID]bool{}
	for _, rec := range recs {
		id := uuid.MustParse(rec.GetId()) // records.Nodes checked that it is a UUID
		switch rec.GetState() {
		case pb.NodeState_NODE_STATE_REMOVED:
			removed[id] = true
			continue
		case pb.NodeState_NODE_STATE_APPROVED:
		default:
			continue
		}
		n := placement.Node{ID: id, OS: rec.GetFacts().GetOs(), Arch: rec.GetFacts().GetArch()}
		if n.OS == "" || n.Arch == "" {
			return nil, nil, fmt.Errorf("daemon: node %s (%s) is approved, but its facts name no OS or CPU type, which placing containers needs", id, rec.GetName())
		}
		switch p, ok := connected[id]; {
		case id == c.id.ID:
			n.Connected, n.Blocked = true, blockedBy(c.latestChecks())
		case ok:
			n.Connected, n.Blocked = true, blockedBy(p.Checks)
		default:
			since := c.leadingSince
			if p, heard := c.table.Peer(id); heard {
				since, n.Blocked = p.LastSeen, blockedBy(p.Checks)
			}
			n.DisconnectedFor = now.Sub(since)
		}
		nodes = append(nodes, n)
	}
	return nodes, removed, nil
}

// blockedBy returns the Doctor check among checks that blocks containers on
// its node (doctor.Blocking), as placement.Node's Blocked gives it: "<check>:
// <found>", or "" if none does.
func blockedBy(checks []doctor.Check) string {
	if b, ok := doctor.Blocking(checks); ok {
		return b.Name + ": " + b.Found
	}
	return ""
}

// moveOff is the copy that Move takes off its node: the container's name, and
// the node. The zero moveOff is none.
type moveOff struct {
	name string
	from uuid.UUID
}

// placeAll is one pass, from in (spec §5.2–§5.5). It reads the platforms of
// each container's image that are due, one at a time (platformsOf); places
// every container (placement.Place), with move's copy left off its node;
// writes each container's assignment record whose content changed; and
// deletes each assignment record whose container is gone. It returns the
// decisions, by container name.
//
// A pass that ctx ends during a read writes nothing, and is ctx's error. A
// write that fails, as one does once this node no longer leads, ends the
// pass, with its error: the next pass writes what is left.
func (c *Core) placeAll(ctx context.Context, in placementInput, move moveOff) (map[string]placement.Decision, error) {
	next := make(map[string]*pb.AssignmentRecord, len(in.workloads)) // each container's next record: its platforms, then its decision
	containers := make([]placement.Container, len(in.workloads))
	for i, w := range in.workloads {
		current := in.assignments[w.Name]
		rec, err := c.platformsOf(ctx, w.Image, current.Rec)
		if err != nil {
			return nil, err
		}
		next[w.Name] = rec
		containers[i] = placement.Container{
			Name:           w.Name,
			Created:        w.Created,
			Placement:      w.Placement,
			Ports:          w.Ports,
			Platforms:      platformsFrom(rec.GetPlatforms()),
			PlatformsKnown: rec.GetPlatformsRead() != nil,
			Assigned:       current.Nodes,
		}
		if w.Name == move.name {
			containers[i].Exclude = move.from
		}
	}
	decisions := placement.Place(in.nodes, containers)

	for _, w := range in.workloads {
		rec := next[w.Name]
		d := decisions[w.Name]
		for _, id := range d.Nodes {
			rec.Nodes = append(rec.Nodes, id.String())
		}
		for _, id := range sortedIDs(d.Unplaced) {
			rec.Unplaced = append(rec.Unplaced, &pb.Unplaced{NodeId: id.String(), Reason: d.Unplaced[id]})
		}
		for _, id := range w.Placement.Nodes {
			if in.removed[id] {
				rec.RemovedNodes = append(rec.RemovedNodes, id.String())
			}
		}
		if current, ok := in.assignments[w.Name]; ok && proto.Equal(rec, current.Rec) {
			continue
		}
		r, err := records.AssignmentRecord(w.Name, rec)
		if err != nil {
			return nil, err
		}
		if err := c.Write(r.Key, r.Value, false); err != nil {
			return nil, err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(in.assignments)) {
		if _, ok := next[name]; ok {
			continue
		}
		if err := c.Delete(store.Key{Kind: store.KindAssignment, ID: name}); err != nil {
			return nil, err
		}
	}
	return decisions, nil
}

// platformsOf returns the platform fields of the next assignment record of a
// container whose image is image, and whose current record is current (nil
// if it has none): current's, unless a read is due (platformsDue), and then
// those a read gives (readPlatforms). It is ctx's error if ctx ends during
// the read, whose failure then says nothing of the registry. A read is made
// only while this node leads: one that no longer does, as an earlier read
// took its time, is ErrNotLeader or ErrNoLeader, and reads nothing more.
func (c *Core) platformsOf(ctx context.Context, image string, current *pb.AssignmentRecord) (*pb.AssignmentRecord, error) {
	if !platformsDue(image, current, c.cfg.Clock.Now()) {
		return &pb.AssignmentRecord{
			Platforms:      current.GetPlatforms(),
			PlatformsImage: current.GetPlatformsImage(),
			PlatformsRead:  current.GetPlatformsRead(),
			PlatformsTried: current.GetPlatformsTried(),
			PlatformsError: current.GetPlatformsError(),
		}, nil
	}
	if err := c.checkLeading(); err != nil {
		return nil, err
	}
	rec := c.readPlatforms(ctx, image, current)
	return rec, ctx.Err()
}

// platformsDue reports whether the platforms of image are to be read at now
// for a container whose current assignment record is current, nil if none
// (spec §5.3): at once if none were tried for image, as when the container is
// created or its Image= changes; then platformsRefresh after a read that
// worked, and platformsRetry after one that failed.
func platformsDue(image string, current *pb.AssignmentRecord, now time.Time) bool {
	if current.GetPlatformsImage() != image || current.GetPlatformsTried() == nil {
		return true
	}
	wait := platformsRefresh
	if current.GetPlatformsError() != "" {
		wait = platformsRetry
	}
	return !now.Before(current.GetPlatformsTried().AsTime().Add(wait))
}

// readPlatforms reads the platforms of image, within platformsTimeout, and
// returns the platform fields of the next assignment record of a container
// whose current record is current, nil if none. A read that works gives its
// list, read now. A read that fails gives its error, and keeps current's
// list, as old as it is, if that is image's: a container is placed by its
// image's last list while its registry cannot be read, and nowhere if it
// never had one (spec §5.3). The list of the image a container ran before
// its Image= changed is no answer for this one, and goes.
func (c *Core) readPlatforms(ctx context.Context, image string, current *pb.AssignmentRecord) *pb.AssignmentRecord {
	now := c.cfg.Clock.Now()
	read, cancel := context.WithTimeout(ctx, platformsTimeout)
	defer cancel()
	platforms, err := c.cfg.Registry.Platforms(read, image)
	rec := &pb.AssignmentRecord{PlatformsImage: image, PlatformsTried: timestamppb.New(now)}
	switch {
	case err == nil:
		for _, p := range platforms {
			rec.Platforms = append(rec.Platforms, &pb.Platform{Os: p.OS, Arch: p.Arch, Variant: p.Variant})
		}
		rec.PlatformsRead = timestamppb.New(now)
		return rec
	case current.GetPlatformsImage() == image:
		rec.Platforms, rec.PlatformsRead = current.GetPlatforms(), current.GetPlatformsRead()
	}
	rec.PlatformsError = fmt.Sprintf("can't read the image's platforms from %s: %v", registry.Host(image), err)
	return rec
}

// platformsFrom returns the platforms of an assignment record as Place takes
// them.
func platformsFrom(ms []*pb.Platform) []registry.Platform {
	platforms := make([]registry.Platform, len(ms))
	for i, m := range ms {
		platforms[i] = registry.Platform{OS: m.GetOs(), Arch: m.GetArch(), Variant: m.GetVariant()}
	}
	return platforms
}

// sortedIDs returns the node IDs that m is keyed by, in node-ID order.
func sortedIDs(m map[uuid.UUID]string) []uuid.UUID {
	return slices.SortedFunc(maps.Keys(m), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
}
