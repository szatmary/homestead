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
	Name            string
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
	RemovedNodes   []uuid.UUID         // IDs in Nodes= that name removed nodes; the caller records them, Place only needs the nodes it is given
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

// Place decides every container's nodes. nodes are the approved nodes only.
// Containers are taken in Created order, then by name, so an earlier one
// keeps its nodes and a later one yields a port it wants. The result is keyed
// by container name. Place does not change its arguments.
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

	copies := map[uuid.UUID]int{} // copies placed on each node so far in this call
	claims := portClaims{}
	out := make(map[string]Decision, len(order))
	for _, c := range order {
		d := placeOne(nodes, c, copies, claims)
		for _, id := range d.Nodes {
			copies[id]++
			claims.add(id, c)
		}
		out[c.Name] = d
	}
	return out
}

// placeOne places a single container. nodes are sorted by ID.
func placeOne(nodes []Node, c Container, copies map[uuid.UUID]int, claims portClaims) Decision {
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

	if c.Placement.All {
		for _, n := range nodes {
			if _, ok := eligible[n.ID]; ok && n.ID != c.Exclude {
				d.Nodes = append(d.Nodes, n.ID)
			}
		}
	} else {
		d.Nodes = keep(c, eligible)
		d.Nodes = addCopies(d.Nodes, nodes, c, eligible, copies)
	}

	full := !c.Placement.All && len(d.Nodes) == c.Placement.Copies
	for _, n := range nodes {
		if slices.Contains(d.Nodes, n.ID) {
			continue
		}
		if _, ok := eligible[n.ID]; ok && !full {
			if why := whyNotChosen(n); why != "" {
				reasons[n.ID] = why
			}
		}
	}
	if len(reasons) > 0 {
		d.Unplaced = reasons
	}
	return d
}

// keep returns the first Copies assigned nodes that are still eligible and
// that failover does not move the copy off, in order (spec §5.2, §5.4).
func keep(c Container, eligible map[uuid.UUID]Node) []uuid.UUID {
	var kept []uuid.UUID
	for _, id := range c.Assigned {
		n, ok := eligible[id]
		if !ok || id == c.Exclude || slices.Contains(kept, id) {
			continue
		}
		if c.Placement.Failover == quadlet.FailoverMove && !n.Connected && n.DisconnectedFor >= MoveAfter {
			continue
		}
		kept = append(kept, id)
	}
	if len(kept) > c.Placement.Copies {
		kept = kept[:c.Placement.Copies]
	}
	return kept
}

// addCopies adds nodes to placed until the container has Copies of them or
// no candidate is left. A candidate is eligible, connected, not blocked and
// holds no copy. The nodes with the fewest copies of any container go first,
// then the lowest ID; nodes are sorted by ID, so a stable sort gives that.
func addCopies(placed []uuid.UUID, nodes []Node, c Container, eligible map[uuid.UUID]Node, copies map[uuid.UUID]int) []uuid.UUID {
	var candidates []Node
	for _, n := range nodes {
		if _, ok := eligible[n.ID]; ok && n.Connected && n.Blocked == "" && n.ID != c.Exclude && !slices.Contains(placed, n.ID) {
			candidates = append(candidates, n)
		}
	}
	slices.SortStableFunc(candidates, func(a, b Node) int { return copies[a.ID] - copies[b.ID] })
	for _, n := range candidates {
		if len(placed) >= c.Placement.Copies {
			break
		}
		placed = append(placed, n.ID)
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
