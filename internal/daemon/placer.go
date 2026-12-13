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

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/placement"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// The leader places each container (spec §5.2–§5.5): it decides which nodes
// run its copies (placement.Place), and writes the decision to the
// container's assignment record, by which each node runs what is assigned to
// it (workloads.go). Only the leader writes assignment records: each pass
// writes through this node's write path, which refuses a node that does not
// lead. The platforms of the containers' images, which the passes place them
// by, are read apart from the passes (platforms.go).

// runPlacer runs the placer's passes (placeOnce) until ctx ends: one at
// once, then one after each store change to a workload, node, assignment or
// device record, and after each read of an image's platforms (wakePlacer),
// after each change of the Table, which brings a node's connection
// (membership.Table.OnChange), and every membership.Interval, which brings
// what the Table does not announce: the Doctor's results and the devices in
// the heartbeats, and the time a node has been disconnected (spec §5.4). A
// pass on a node that does not lead does nothing.
//
// Passes never overlap. Each answers every wake-up and tick before it
// starts: those that come while it runs ask for one pass more, not one each.
// The run starts with nothing of an earlier run's lead (forgetLeading): a
// node it has never heard from has been disconnected since the run's first
// pass found this node leading.
func (c *Core) runPlacer(ctx context.Context) error {
	c.placeMu.Lock()
	c.forgetLeading()
	c.placeMu.Unlock()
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
		c.placeOnce()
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
// a failure logged while this node led is closed, at Info.
func (c *Core) placeOnce() {
	err := c.place()
	switch {
	case err == nil:
		c.placements.Recovered(struct{}{}, "placement works again")
	case errors.Is(err, ErrNotLeader), errors.Is(err, ErrNoLeader):
		c.placements.Recovered(struct{}{}, "placement stopped: this node does not lead")
	default:
		c.placements.Failed(struct{}{}, "placement failed", err)
	}
}

// wakePlacer tells the placer that a store change, or a read of an image's
// platforms, calls for a pass, unless one is called for already.
func (c *Core) wakePlacer() { wake(c.placerDue) }

// place runs one pass (placeAll), if this node leads, and is ErrNotLeader or
// ErrNoLeader otherwise.
func (c *Core) place() error {
	c.placeMu.Lock()
	defer c.placeMu.Unlock()
	in, err := c.readPlacementInput()
	if err != nil {
		return err
	}
	_, err = c.placeAll(in, moveOff{})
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
// Move is one pass with the copy left off its node, which, as every pass,
// waits for no read of an image's platforms. Nothing of it is kept: later
// passes keep the copy where it went, as they keep every assigned node
// (placement.Place).
func (c *Core) MoveCopy(_ context.Context, name string, from uuid.UUID) error {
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
	decisions, err := c.placeAll(in, moveOff{names: []string{name}, from: from})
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
// name, with the reason unplaced gives for each other node, ordered by name,
// then ID, as the container's page orders them.
func (c *Core) cannotMove(name string, from uuid.UUID, unplaced map[uuid.UUID]string) string {
	msg := fmt.Sprintf("no other node can take %s's copy from %s", name, c.nodeLabel(from))
	others := make([]namedMember, 0, len(unplaced))
	for id := range unplaced {
		others = append(others, namedMember{id: id, name: c.nameOf(id)})
	}
	slices.SortFunc(others, byName)
	var reasons []string
	for _, m := range others {
		reasons = append(reasons, c.nodeLabel(m.id)+": "+unplaced[m.id])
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
	now         time.Time                                 // the moment
	workloads   []records.Workload                        // every container, by name
	assignments map[string]records.Assignment             // the assignment record of each container that has one, and of any that is gone, by name
	nodes       []placement.Node                          // the approved nodes (placementNodes)
	removed     map[uuid.UUID]bool                        // the IDs of the REMOVED nodes
	shares      map[string]devices.Share                  // every share, by name
	listings    []devices.Listing                         // the devices of the nodes (deviceListings)
	synced      map[string]records.Synced                 // the synced record of each container that has one, by name
	positions   map[uuid.UUID][]membership.MirrorPosition // how far the nodes' copies of Synced folders have come, by node (copyPositions)
}

// readPlacementInput returns what a pass places from now, if this node leads,
// and ErrNotLeader or ErrNoLeader otherwise, having read nothing, and
// forgotten what it knew as the leader (forgetLeading); placeMu must be held.
// It notes when this node began leading (leadingSince): at the first pass
// that finds it leading since the last that found it not, or since the
// placer's run began.
func (c *Core) readPlacementInput() (placementInput, error) {
	if err := c.checkLeading(); err != nil {
		c.forgetLeading()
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
	ds, err := records.Devices(s)
	if err != nil {
		return placementInput{}, fmt.Errorf("daemon: load the device records: %w", err)
	}
	shares := make(map[string]devices.Share, len(ds))
	for _, d := range ds {
		shares[d.Name] = d
	}
	ss, err := records.SyncedAll(s)
	if err != nil {
		return placementInput{}, fmt.Errorf("daemon: load the synced records: %w", err)
	}
	synced := make(map[string]records.Synced, len(ss))
	for _, r := range ss {
		synced[r.Name] = r
	}
	return placementInput{
		now: now, workloads: ws, assignments: assignments, nodes: nodes, removed: removed,
		shares: shares, listings: c.deviceListings(nodes), synced: synced, positions: c.copyPositions(nodes),
	}, nil
}

// copyPositions returns how far the copies of Synced folders on nodes have
// come, by node: this node's as it reads them now (mirrorPositions), and a
// peer's as its latest heartbeat reports them, whether it is still
// connected or not. A peer never heard from reports none.
func (c *Core) copyPositions(nodes []placement.Node) map[uuid.UUID][]membership.MirrorPosition {
	out := make(map[uuid.UUID][]membership.MirrorPosition, len(nodes))
	for _, n := range nodes {
		if n.ID == c.id.ID {
			out[n.ID] = c.mirrorPositions()
		} else if p, heard := c.table.Peer(n.ID); heard {
			out[n.ID] = p.Mirrors
		}
	}
	return out
}

// positionsOfContainer returns the positions, by node, of the copies of
// the Synced folders of the container name, of all in positions.
func positionsOfContainer(name string, positions map[uuid.UUID][]membership.MirrorPosition) map[uuid.UUID][]membership.MirrorPosition {
	out := map[uuid.UUID][]membership.MirrorPosition{}
	for node, ps := range positions {
		for _, p := range ps {
			if p.Container == name {
				out[node] = append(out[node], p)
			}
		}
	}
	return out
}

// forgetLeading drops what this node knows only while it leads: when it began
// leading, and the reads of image platforms that no pass has written. placeMu
// must be held.
func (c *Core) forgetLeading() {
	c.leadingSince = time.Time{}
	c.platformReads.forget()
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

// moveOff is the copies a pass takes off a node, as Move takes one, and a
// removal those of the Synced containers the node owns: the containers'
// names, and the node. The zero moveOff is none.
type moveOff struct {
	names []string
	from  uuid.UUID
}

// placeAll is one pass, from in (spec §5.2–§5.5). It places every container
// (placement.Place), with move's copy left off its node, by the platforms its
// assignment record holds, or by the read of its image's that is done since
// (nextPlatforms), by where its devices are (placementDevices), and by how
// far the nodes' copies of its Synced folders have come; writes
// each container's assignment record whose content changed, with the shares
// its Device= lines name; deletes each assignment record whose container is
// gone; and asks for the reads of image platforms that are due
// (platformsDue), which it does not wait for. A container with Synced
// folders whose one copy goes to a node its synced record doesn't name as
// owner has the record written first, naming it (records.NextSynced): the
// node mounts the folders only as their owner. It returns the decisions, by
// container name.
//
// A write that fails, as one does once this node no longer leads, ends the
// pass, with its error: the next pass writes what is left, the reads this one
// was to write among them.
func (c *Core) placeAll(in placementInput, move moveOff) (map[string]placement.Decision, error) {
	inUse := make(map[string]bool, len(in.workloads))
	for _, w := range in.workloads {
		inUse[w.Image] = true
	}
	reads := c.platformReads.finished(inUse)
	next := make(map[string]*pb.AssignmentRecord, len(in.workloads)) // each container's next record: its platforms, then its decision
	containers := make([]placement.Container, len(in.workloads))
	var due []string
	for i, w := range in.workloads {
		current := in.assignments[w.Name]
		var read *platformsRead
		if r, ok := reads[w.Image]; ok {
			read = &r
		}
		rec := nextPlatforms(w.Image, current.Rec, read)
		if platformsDue(w.Image, rec, in.now) {
			due = append(due, w.Image)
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
			Devices:        placementDevices(w.Devices, in.shares, in.listings, c.nodeLabel),
		}
		if len(w.Synced) > 0 {
			containers[i].Synced, containers[i].Positions = w.Synced, positionsOfContainer(w.Name, in.positions)
			r, ok := in.synced[w.Name]
			containers[i].PreviousGone = !ok || r.Previous == uuid.Nil || c.gone(r.Previous)
		}
		if slices.Contains(move.names, w.Name) {
			containers[i].Exclude = move.from
		}
	}
	// The reader is woken while any image is wanted, not only as one is first
	// asked for: a reader that stopped with images wanted, as it does when
	// this node loses the lead for a moment, reads them at the next pass.
	if c.platformReads.want(due) {
		c.wakePlatformReader()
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
		// Spares are set, none or some, for a number of copies the leader
		// placed, so that a record tells "nowhere to go" from "not known".
		if !w.Placement.All && rec.GetPlatformsRead() != nil {
			rec.Spares = &pb.NodeIDs{}
			for _, id := range d.Spares {
				rec.Spares.Ids = append(rec.Spares.Ids, id.String())
			}
		}
		for _, id := range w.Placement.Nodes {
			if in.removed[id] {
				rec.RemovedNodes = append(rec.RemovedNodes, id.String())
			}
		}
		for _, name := range w.Devices {
			if s, ok := in.shares[name]; ok {
				rec.Devices = append(rec.Devices, devices.ShareToProto(s))
			}
		}
		if err := c.writeOwner(w, d, in.synced, in.positions); err != nil {
			return nil, err
		}
		if current, ok := in.assignments[w.Name]; ok && proto.Equal(rec, current.Rec) {
			continue
		}
		r, err := records.AssignmentRecord(w.Name, rec)
		if err != nil {
			return nil, err
		}
		if err := c.Write(r.Key, r.Value); err != nil {
			return nil, fmt.Errorf("daemon: write the assignment of %s: %w", w.Name, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(in.assignments)) {
		if _, ok := next[name]; ok {
			continue
		}
		if err := c.Delete(store.Key{Kind: store.KindAssignment, ID: name}); err != nil {
			return nil, fmt.Errorf("daemon: delete the assignment of %s, which no container has: %w", name, err)
		}
	}
	c.platformReads.written(reads)
	return decisions, nil
}

// writeOwner writes the synced record of w, a container with Synced
// folders, if d, its decision, places its one copy on a node the record of
// it in synced doesn't name as owner, or if it has none: with the owner it
// names as previous if that node started as owner, by positions
// (startedAsOwner), and the previous owner it names otherwise
// (records.NextSynced).
func (c *Core) writeOwner(w records.Workload, d placement.Decision, synced map[string]records.Synced, positions map[uuid.UUID][]membership.MirrorPosition) error {
	if len(w.Synced) == 0 || len(d.Nodes) != 1 {
		return nil
	}
	current, ok := synced[w.Name]
	if ok && current.Owner == d.Nodes[0] {
		return nil
	}
	r, err := records.NextSynced(w.Name, current, ok, d.Nodes[0], ok && startedAsOwner(current, positions))
	if err != nil {
		return err
	}
	if err := c.Write(r.Key, r.Value); err != nil {
		return fmt.Errorf("daemon: write the synced record of %s: %w", w.Name, err)
	}
	return nil
}

// startedAsOwner reports whether the owner r names started its container
// as the owner of its Synced folders, at r's generation, by positions, the
// latest each node reported, connected or not: some node's copy holds the
// owner's own log of that generation, its own or a mirror's, which takes
// that log only once the owner starts. A removed owner's reports are gone,
// as are those of one unheard since this node began leading, but its
// mirrors' still say. One whose takeover waits, or was cut off, has no log
// of its own: its container never ran there as r's.
func startedAsOwner(r records.Synced, positions map[uuid.UUID][]membership.MirrorPosition) bool {
	for _, ps := range positions {
		if slices.ContainsFunc(ps, func(p membership.MirrorPosition) bool {
			return p.Container == r.Name && p.Owner == r.Owner && p.Generation == r.Generation && p.LogNumber != 0
		}) {
			return true
		}
	}
	return false
}

// sortedIDs returns the node IDs that m is keyed by, in node-ID order.
func sortedIDs(m map[uuid.UUID]string) []uuid.UUID {
	return slices.SortedFunc(maps.Keys(m), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
}
