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
	Blocked         string        // "" or "<check>: <found>", the Doctor check that blocks containers here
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
}

// Decision is where one container runs and why the other nodes do not.
type Decision struct {
	// Nodes run the container, in order. It is nil when there are none.
	Nodes []uuid.UUID
	// Unplaced gives the reason for each node that does not run the
	// container and has one: ineligible nodes always, and eligible nodes only
	// while the container is short of copies. Eligible nodes it does not need
	// are absent. It is nil when no node has a reason.
	Unplaced map[uuid.UUID]string
}

// Place decides every container's nodes. nodes are the approved nodes only,
// each ID once. Containers are taken in Created order, then by name, so an
// earlier one keeps its nodes and a later one yields a port it wants. The
// result is keyed by container name. Place does not change its arguments.
//
// The count of copies per node, which decides where an added copy goes,
// starts from every container's current assignment, so a node that a later
// container already runs on counts as loaded. An added copy never takes a
// node where another container's current assignment holds a host port it
// wants: that would displace a running copy.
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

	copies := map[uuid.UUID]int{} // copies on each node: current assignments, replaced by decisions as they are made
	for _, c := range order {
		for _, id := range distinct(c.Assigned) {
			copies[id]++
		}
	}
	claims := portClaims{} // host ports held by the containers placed so far
	out := make(map[string]Decision, len(order))
	for i, c := range order {
		for _, id := range distinct(c.Assigned) {
			copies[id]--
		}
		later := portClaims{} // host ports held by the containers not yet placed, by their current assignments
		for _, l := range order[i+1:] {
			for _, id := range distinct(l.Assigned) {
				later.add(id, l)
			}
		}
		d := placeOne(nodes, c, copies, claims, later)
		for _, id := range d.Nodes {
			copies[id]++
			claims.add(id, c)
		}
		out[c.Name] = d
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

// placeOne places a single container. nodes are sorted by ID.
func placeOne(nodes []Node, c Container, copies map[uuid.UUID]int, claims, later portClaims) Decision {
	if !c.PlatformsKnown {
		return Decision{}
	}
	var d Decision
	eligible := map[uuid.UUID]Node{}
	reasons := map[uuid.UUID]string{}
	for _, n := range nodes {
		if why := whyNotEligible(n, c, claims); why != "" {
			reasons[n.ID] = why
		} else {
			eligible[n.ID] = n
		}
	}

	// A node where a later container's running copy holds a port this
	// container wants is passed over for an added copy; it is not eligible
	// in general, since a copy already there stays.
	held := map[uuid.UUID]string{}
	for id := range eligible {
		if slices.Contains(c.Assigned, id) {
			continue
		}
		if port, owner, ok := later.clash(id, c.Ports); ok {
			held[id] = portReason(port, owner)
		}
	}

	needsReason := true // an eligible node that is not used gets a reason only while copies are missing
	if c.Placement.All {
		for _, n := range nodes {
			if _, ok := eligible[n.ID]; ok && held[n.ID] == "" {
				d.Nodes = append(d.Nodes, n.ID)
			}
		}
	} else {
		d.Nodes = place(nodes, c, eligible, held, copies)
		needsReason = len(d.Nodes) < c.Placement.Copies
	}

	if needsReason {
		for _, n := range nodes {
			if _, ok := eligible[n.ID]; !ok || slices.Contains(d.Nodes, n.ID) {
				continue
			}
			if why := held[n.ID]; why != "" {
				reasons[n.ID] = why
			} else if why := whyNotChosen(n); why != "" {
				reasons[n.ID] = why
			}
		}
	}
	if len(reasons) > 0 {
		d.Unplaced = reasons
	}
	return d
}

// slot is one assigned node and whether failover wants the copy moved.
type slot struct {
	id   uuid.UUID
	move bool
}

// place chooses the nodes of a Copies=N container (spec §5.2, §5.4). It
// keeps the first N assigned nodes that are still eligible, in order. A copy
// that failover or Move wants moved takes the next candidate; with none, it
// stays, so nothing is removed to be created again. Missing copies are then
// added from the candidates.
func place(nodes []Node, c Container, eligible map[uuid.UUID]Node, held map[uuid.UUID]string, copies map[uuid.UUID]int) []uuid.UUID {
	var kept []slot
	for _, id := range distinct(c.Assigned) {
		n, ok := eligible[id]
		if !ok {
			continue
		}
		away := c.Placement.Failover == quadlet.FailoverMove && !n.Connected && n.DisconnectedFor >= MoveAfter
		kept = append(kept, slot{id, away || id == c.Exclude})
	}
	if len(kept) > c.Placement.Copies {
		kept = kept[:c.Placement.Copies]
	}

	// Candidates are eligible, connected, not blocked, hold no copy, and are
	// not passed over. The fewest copies of any container go first, then the
	// lowest ID; nodes are sorted by ID, so a stable sort gives that.
	var candidates []Node
	for _, n := range nodes {
		_, ok := eligible[n.ID]
		if ok && n.Connected && n.Blocked == "" && n.ID != c.Exclude && held[n.ID] == "" &&
			!slices.ContainsFunc(kept, func(s slot) bool { return s.id == n.ID }) {
			candidates = append(candidates, n)
		}
	}
	slices.SortStableFunc(candidates, func(a, b Node) int { return copies[a.ID] - copies[b.ID] })

	var placed []uuid.UUID
	for _, s := range kept {
		if s.move && len(candidates) > 0 {
			placed = append(placed, candidates[0].ID)
			candidates = candidates[1:]
		} else {
			placed = append(placed, s.id)
		}
	}
	for len(placed) < c.Placement.Copies && len(candidates) > 0 {
		placed = append(placed, candidates[0].ID)
		candidates = candidates[1:]
	}
	return placed
}

// portClaims records which container holds each host port on each node, for
// the containers placed so far.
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

// clash returns the first of ports that an earlier container holds on the
// node, with that container's name.
func (p portClaims) clash(node uuid.UUID, ports []quadlet.HostPort) (port string, owner string, ok bool) {
	for _, hp := range ports {
		if name, held := p[node][hp]; held {
			return portName(hp), name, true
		}
	}
	return "", "", false
}
