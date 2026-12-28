// Package placement decides which nodes run each container's copies (spec
// §5.2). It is a pure function: the leader's placer builds the inputs from
// the store, calls Place, and writes one assignment record per container
// from each Decision.
package placement

import (
	"bytes"
	"cmp"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/registry"
)

// MoveAfter is how long a node is disconnected before a copy with
// Failover=move is placed again (spec §5.4). It is long enough that a
// board's reboot does not move anything.
const MoveAfter = 5 * time.Minute

// Node is one approved node as the leader sees it.
type Node struct {
	ID              uuid.UUID
	OS, Arch        string        // Go's names: "linux", "arm64"
	Connected       bool          // false when the leader has no connection to it
	DisconnectedFor time.Duration // 0 when connected
	// ServicesSilentFor is how long the node's services haven't answered
	// its daemon, as the leader last heard: 0 while they answer, within
	// membership.DownAfter, and on a node that runs none.
	ServicesSilentFor time.Duration
	Blocked           string // "" or "<check>: <found>", the Doctor check that blocks containers here
}

// Container is one container to place, with what the rule needs to know.
type Container struct {
	Name           string
	Created        time.Time
	Placement      quadlet.Placement
	Ports          []quadlet.HostPort
	Platforms      []registry.Platform // the image's builds as last read
	PlatformsKnown bool                // false: never read, so the container is placed nowhere
	Assigned       []uuid.UUID         // the current assignment, in order
	Exclude        uuid.UUID           // a node that Move leaves out; uuid.Nil for none
	Devices        []Device            // the shares its file names in Device=, in order
	Stopped        bool                // it isn't to run: its copies stay on nodes that go away, until it is started
}

// Device is a share a container names, as the leader finds its device: on
// Node, or, when Waiting says why, nowhere it can be used, with Node
// uuid.Nil.
type Device struct {
	Share   string
	Node    uuid.UUID
	Waiting string // "" when the device is on Node
	Many    bool   // many containers may use it at once; otherwise one, the earliest created
}

// Decision is where one container runs and why the other nodes do not.
type Decision struct {
	// Nodes run the container, in order. It is nil when there are none.
	Nodes []uuid.UUID
	// Unplaced gives the reason for each node that does not run the
	// container and has one: ineligible nodes always, and eligible nodes only
	// while the container is short of copies, or while a copy that is to
	// move stays on its node, as no other node could take it: one whose node
	// has been disconnected for MoveAfter, with Failover=move, or one that
	// Exclude leaves off its node. Eligible nodes it does not need are
	// absent. It is nil when no node has a reason.
	Unplaced map[uuid.UUID]string
	// Spares, for a number of copies, are the nodes it does not run on that
	// could take a copy that moves: eligible, connected, not blocked, not
	// left out by Exclude, and with no port it wants held by a later
	// container, by that container's current assignment or its decision. They
	// are in node order. It is nil when there are none, and for a container
	// on every node.
	Spares []uuid.UUID
}

// unit is what is placed as one: a container on its own, or the containers
// of a group, earliest first.
type unit []Container

// units returns order, the containers as they are taken, as units: a group's
// stands where its first member does. A member whose image's platforms have
// never been read is a unit of its own, placed nowhere, so that it doesn't
// stop the rest of its group.
func units(order []Container) []unit {
	var out []unit
	groups := map[string]int{} // the index in out of each group's unit
	for _, c := range order {
		group := c.Placement.Group
		if group == "" || !c.PlatformsKnown {
			out = append(out, unit{c})
			continue
		}
		if i, ok := groups[group]; ok {
			out[i] = append(out[i], c)
			continue
		}
		groups[group] = len(out)
		out = append(out, unit{c})
	}
	return out
}

// whole returns u as the one container its nodes are chosen for: it has
// every member's ports and assigned nodes, stays if any member does, leaves
// out the node any member leaves out, and is stopped only if all are.
func (u unit) whole() Container {
	w := u[0]
	w.Ports, w.Assigned = slices.Clone(w.Ports), slices.Clone(w.Assigned)
	for _, c := range u[1:] {
		w.Ports = append(w.Ports, c.Ports...)
		w.Assigned = append(w.Assigned, c.Assigned...)
		if c.Placement.Failover == quadlet.FailoverStay {
			w.Placement.Failover = quadlet.FailoverStay
		}
		if c.Exclude != uuid.Nil {
			w.Exclude = c.Exclude
		}
		w.Stopped = w.Stopped && c.Stopped
	}
	return w
}

// Place decides every container's nodes. nodes are the approved nodes only,
// each ID once. Containers are taken in Created order, then by name, so an
// earlier one keeps its nodes and a later one yields a port it wants. The
// result is keyed by container name. Place does not change its arguments.
//
// The count of copies per node, which decides where an added copy goes,
// starts from every container's current assignment, so a node that a later
// container already runs on counts as loaded. Each container's own copies
// are replaced by its decision as it is made.
//
// The containers of a group (Placement.Group) are placed as one, when the
// first of them is taken, on a node that each could run on. A reason that is
// another member's starts with its name.
//
// An added copy never takes a node where a later container's current
// assignment holds a host port it wants: that would displace a running copy.
// Only later containers are checked, since an earlier one counts by its new
// decision. A later container holds its ports on an assigned node only if
// that node passes its own checks that do not depend on placement: the node
// list, Linux, the image's platforms and its devices. Those drops are seen
// here. A node a later container drops for other reasons (Copies lowered,
// Exclude) still holds its ports for this pass; the next pass settles it.
//
// A device that one container may use at a time goes to the first container,
// in that order, that names it and is placed on a node: a later one that
// names it is placed nowhere.
func Place(nodes []Node, containers []Container) map[string]Decision {
	nodes = slices.Clone(nodes)
	slices.SortFunc(nodes, func(a, b Node) int { return bytes.Compare(a.ID[:], b.ID[:]) })
	order := slices.Clone(containers)
	slices.SortFunc(order, func(a, b Container) int {
		if c := a.Created.Compare(b.Created); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})

	byID := make(map[uuid.UUID]Node, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}
	copies := map[uuid.UUID]int{} // copies on each node: current assignments, replaced by decisions as they are made
	for _, c := range order {
		for _, id := range distinct(c.Assigned) {
			copies[id]++
		}
	}
	claims := portClaims{}      // host ports held by the containers placed so far
	used := map[string]string{} // each device of one use that a container placed so far holds, by share: the container
	out := make(map[string]Decision, len(order))
	all := units(order)
	for i, u := range all {
		for _, c := range u {
			for _, id := range distinct(c.Assigned) {
				copies[id]--
			}
		}
		later := portClaims{} // host ports held by the containers not yet placed, by their current assignments
		for _, l := range all[i+1:] {
			if !l[0].PlatformsKnown {
				continue
			}
			for _, c := range l {
				for _, id := range distinct(c.Assigned) {
					if n, ok := byID[id]; ok && l.canRunOn(n) {
						later.add(id, c)
					}
				}
			}
		}
		for k, d := range placeUnit(nodes, u, copies, claims, later, used) {
			c := u[k]
			for _, id := range d.Nodes {
				copies[id]++
				claims.add(id, c)
			}
			if d.Nodes != nil {
				for _, dev := range c.Devices {
					if _, taken := used[dev.Share]; !taken && !dev.Many {
						used[dev.Share] = c.Name
					}
				}
			}
			out[c.Name] = d
		}
	}

	// A later container's decision is made after an earlier one's spares: a
	// node it is placed on, with a port the earlier one wants, is not spare.
	later := portClaims{}
	for _, u := range slices.Backward(all) {
		ports := u.whole().Ports
		for _, c := range u {
			d := out[c.Name]
			d.Spares = slices.DeleteFunc(d.Spares, func(id uuid.UUID) bool {
				_, _, held := later.clash(id, ports)
				return held
			})
			if len(d.Spares) == 0 {
				d.Spares = nil
			}
			out[c.Name] = d
		}
		for _, c := range u {
			for _, id := range out[c.Name].Nodes {
				later.add(id, c)
			}
		}
	}
	return out
}

// distinct returns ids without repeats, in order.
func distinct(ids []uuid.UUID) []uuid.UUID {
	var out []uuid.UUID
	for _, id := range ids {
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// placeUnit places one unit, and returns its members' decisions, in their
// order. nodes are sorted by ID.
func placeUnit(nodes []Node, u unit, copies map[uuid.UUID]int, claims, later portClaims, used map[string]string) []Decision {
	out := make([]Decision, len(u))
	if !u[0].PlatformsKnown {
		return out
	}
	c := u.whole()
	reasons := make([]map[uuid.UUID]string, len(u))
	for k := range reasons {
		reasons[k] = map[uuid.UUID]string{}
	}
	eligible := map[uuid.UUID]Node{}
	conflict := u.conflict()
	whys := make([]string, len(u))
	for _, n := range nodes {
		for k, m := range u {
			whys[k] = whyNotEligible(n, m, claims, used)
		}
		fits := true
		for k := range u {
			if why := cmp.Or(blame(u, whys, k), conflict); why != "" {
				reasons[k][n.ID], fits = why, false
			}
		}
		if fits {
			eligible[n.ID] = n
		}
	}

	// A node where a later container's running copy holds a port that a
	// member wants stays eligible, so a copy already there stays, but is
	// passed over for an added copy.
	held := map[uuid.UUID][]string{} // each member's reason, on the nodes that have one
	for id := range eligible {
		whys := make([]string, len(u))
		for k, m := range u {
			if slices.Contains(m.Assigned, id) {
				continue
			}
			if port, owner, ok := later.clash(id, m.Ports); ok {
				whys[k] = portReason(port, owner)
				held[id] = whys
			}
		}
	}

	// An eligible node that is not used gets a reason only while copies are
	// missing, or while a copy that is to move stays on its node, as no other
	// node could take it: that copy counts as missing.
	var chosen, spares []uuid.UUID
	needsReason := true
	if c.Placement.All {
		for _, n := range nodes {
			if _, ok := eligible[n.ID]; ok && held[n.ID] == nil {
				chosen = append(chosen, n.ID)
			}
		}
	} else {
		chosen = place(nodes, c, eligible, held, copies)
		needsReason = len(chosen) < int(c.Placement.Copies) ||
			slices.ContainsFunc(chosen, func(id uuid.UUID) bool { return toMove(c, eligible[id]) })
		for _, n := range nodes {
			if _, ok := eligible[n.ID]; ok && canTake(c, n, held) && !slices.Contains(chosen, n.ID) {
				spares = append(spares, n.ID)
			}
		}
	}

	for k := range u {
		if needsReason {
			for _, n := range nodes {
				if _, ok := eligible[n.ID]; !ok || slices.Contains(chosen, n.ID) {
					continue
				}
				if whys := held[n.ID]; whys != nil {
					reasons[k][n.ID] = blame(u, whys, k)
				} else if why := whyNotChosen(n); why != "" {
					reasons[k][n.ID] = why
				}
			}
		}
		out[k] = Decision{Nodes: slices.Clone(chosen), Spares: slices.Clone(spares)}
		if len(reasons[k]) > 0 {
			out[k].Unplaced = reasons[k]
		}
	}
	return out
}

// slot is one assigned node and whether the copy is to move: failover wants
// it moved, or Move left its node out.
type slot struct {
	id   uuid.UUID
	move bool
}

// place chooses the nodes of a Copies=N container (spec §5.2, §5.4). It
// keeps the first N assigned nodes that are still eligible, in order. A copy
// that is to move takes, in order, a surplus assigned node that stays (one
// past the first N, eligible, connected, not blocked and not itself moving), then the next
// candidate; with neither, it stays, so nothing is removed to be created
// again. Missing copies are then added from the candidates.
func place(nodes []Node, c Container, eligible map[uuid.UUID]Node, held map[uuid.UUID][]string, copies map[uuid.UUID]int) []uuid.UUID {
	var assigned []slot
	for _, id := range distinct(c.Assigned) {
		if n, ok := eligible[id]; ok {
			assigned = append(assigned, slot{id, toMove(c, n)})
		}
	}
	wanted := int(c.Placement.Copies) // an int holds every uint32 (quadlet.Placement)
	kept, surplus := assigned, []slot(nil)
	if len(assigned) > wanted {
		kept, surplus = assigned[:wanted], assigned[wanted:]
	}
	var spare []uuid.UUID
	for _, s := range surplus {
		if n := eligible[s.id]; !s.move && n.Connected && n.Blocked == "" {
			spare = append(spare, s.id)
		}
	}

	// Candidates are eligible nodes that can take a copy and hold none,
	// those with the fewest copies of any container first, then the lowest
	// ID: nodes are sorted by ID, so a stable sort gives that.
	var candidates []uuid.UUID
	var byLoad []Node
	for _, n := range nodes {
		_, ok := eligible[n.ID]
		if ok && canTake(c, n, held) && !slices.ContainsFunc(assigned, func(s slot) bool { return s.id == n.ID }) {
			byLoad = append(byLoad, n)
		}
	}
	slices.SortStableFunc(byLoad, func(a, b Node) int { return copies[a.ID] - copies[b.ID] })
	for _, n := range byLoad {
		candidates = append(candidates, n.ID)
	}

	var placed []uuid.UUID
	for _, s := range kept {
		switch {
		case !s.move:
			placed = append(placed, s.id)
		case len(spare) > 0:
			placed = append(placed, spare[0])
			spare = spare[1:]
		case len(candidates) > 0:
			placed = append(placed, candidates[0])
			candidates = candidates[1:]
		default:
			placed = append(placed, s.id)
		}
	}
	for len(placed) < wanted && len(candidates) > 0 {
		placed = append(placed, candidates[0])
		candidates = candidates[1:]
	}
	return placed
}

// canTake reports whether the eligible node n could take a copy of c: it is
// connected, not blocked, not left out by Exclude, and no later container's
// copy holds a port there that c wants (held).
func canTake(c Container, n Node, held map[uuid.UUID][]string) bool {
	return n.Connected && n.Blocked == "" && n.ID != c.Exclude && held[n.ID] == nil
}

// toMove reports whether c's copy on node n is to move: failover wants it
// moved, as n has been disconnected for MoveAfter and c has Failover=move and
// isn't stopped, or Move leaves n out.
func toMove(c Container, n Node) bool {
	away := !c.Stopped && c.Placement.Failover == quadlet.FailoverMove && !n.Connected && n.DisconnectedFor >= MoveAfter
	return away || n.ID == c.Exclude
}

// portClaims records which container holds each host port on each node: for
// earlier containers by their new decisions, for later ones by their current
// assignments.
type portClaims map[uuid.UUID]map[quadlet.HostPort]string

func (p portClaims) add(node uuid.UUID, c Container) {
	for _, port := range c.Ports {
		if p[node] == nil {
			p[node] = map[quadlet.HostPort]string{}
		}
		if _, held := p[node][port]; !held {
			p[node][port] = c.Name
		}
	}
}

// clash returns the first of ports that a container recorded here holds on
// the node, with that container's name.
func (p portClaims) clash(node uuid.UUID, ports []quadlet.HostPort) (port string, owner string, ok bool) {
	for _, hp := range ports {
		if name, held := p[node][hp]; held {
			return portName(hp), name, true
		}
	}
	return "", "", false
}
