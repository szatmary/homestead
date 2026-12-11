package storage

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/clock"
)

// TakeoverAfter is how long a node that holds a record keeps it after this
// node first saw its container assigned to another node. Then the node the
// container moved to is served, and the old one refused from then on: an old
// copy left running after a network split writes for at most this long, and
// never at the same time as the new one.
const TakeoverAfter = 30 * time.Second

// Folder is a paired storage record that this node keeps: one container's
// folders, one for each path in the container.
type Folder struct {
	ID        uuid.UUID
	Container string
	Created   []string // the paths whose folders have been made
	Erase     bool     // marked for deletion
}

// View is what the gate knows of the cluster's records: the paired storage
// records this node keeps, by ID, and the node each container is assigned
// to, by container name.
type View struct {
	Folders  map[uuid.UUID]Folder
	Assigned map[string]uuid.UUID
}

// The reasons the gate refuses a claim, or ends a hold.
var (
	errNotReady    = errors.New("storage: this node hasn't yet learned what its storage client holds")
	errNotAssigned = errors.New("storage: not assigned")
	errMoved       = errors.New("storage: the container moved to another node")
	errLeft        = errors.New("storage: the paired storage left this node's records")
	errHeldAnew    = errors.New("storage: held anew by the same node")
	errReleased    = errors.New("storage: released")
)

// Gate admits one node at a time to each paired storage record this node
// keeps: the node the container is assigned to, once the node that held the
// record before has let go, or TakeoverAfter has passed since this node's
// view first showed the move. This node's own storage client is never taken
// over: it holds a record until SetLocal leaves it out. Who holds a record is
// kept in memory only, so after a restart the gate admits no one until
// SetLocal has said what the client holds.
type Gate struct {
	self  uuid.UUID
	clock clock.Clock

	mu      sync.Mutex
	view    View
	ready   bool                // SetLocal has been called
	local   map[uuid.UUID]bool  // the records this node's storage client holds
	holds   map[uuid.UUID]*hold // each record's holder on another node
	changed chan struct{}       // closed, and replaced, at every change
}

// hold is a node's hold on a record, from the claim that granted it until it
// ends.
type hold struct {
	record uuid.UUID
	node   uuid.UUID
	// movedAt is when this node's view first showed the record's container
	// assigned to another node; zero while it is assigned to node.
	movedAt time.Time
	// ended is why the hold ended; nil until then. A hold past its takeover
	// moment has ended once it is taken over.
	ended error
}

// grant is the outcome of a claim: the hold granted, or the node that holds
// the record now; and the record.
type grant struct {
	hold   *hold
	holder uuid.UUID
	folder Folder
}

// NewGate returns the gate of node self, which admits no one until SetView
// and SetLocal.
func NewGate(self uuid.UUID, c clock.Clock) *Gate {
	return &Gate{self: self, clock: c, local: map[uuid.UUID]bool{}, holds: map[uuid.UUID]*hold{}, changed: make(chan struct{})}
}

// SetView sets the records this node keeps and the assignments, which the
// gate takes over: the caller doesn't change them afterwards. A hold on a
// record that left the view ends. A container that moved starts the
// TakeoverAfter of its holder.
func (g *Gate) SetView(v View) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.clock.Now()
	g.view = v
	for id, h := range g.holds {
		f, ok := v.Folders[id]
		switch {
		case !ok:
			h.ended = errLeft
			delete(g.holds, id)
		case v.Assigned[f.Container] == h.node:
			h.movedAt = time.Time{}
		case h.movedAt.IsZero():
			h.movedAt = now
			g.signalAfter(TakeoverAfter)
		}
	}
	g.signal()
}

// SetLocal sets the records this node's storage client holds, and makes the
// gate ready: until the first call, it admits no one.
func (g *Gate) SetLocal(held []uuid.UUID) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.local = make(map[uuid.UUID]bool, len(held))
	for _, id := range held {
		g.local[id] = true
	}
	g.ready = true
	g.signal()
}

// ClaimLocal claims record id for this node's storage client, if the record's
// container is assigned to this node and no other node holds it; then the
// client holds it until SetLocal leaves it out. Otherwise ok is false, and
// holder is the node that holds the record now, or the nil UUID if the gate
// isn't ready, doesn't keep the record, or the container isn't assigned to
// this node.
func (g *Gate) ClaimLocal(id uuid.UUID) (holder uuid.UUID, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.local[id] {
		return g.self, true
	}
	_, waitFor, err := g.admit(id, g.self)
	if err != nil {
		return uuid.Nil, false
	}
	if waitFor != uuid.Nil {
		return waitFor, false
	}
	g.takeOver(id, g.self)
	g.local[id] = true
	g.signal()
	return g.self, true
}

// claim claims record id for node, another node. It is granted a hold, or
// told the node it waits for; it is refused with errNotReady before SetLocal,
// and with errNotAssigned unless the container is assigned to node. A claim
// by a node that holds the record already ends its old hold, with
// errHeldAnew: the node has lost the stream that held it.
func (g *Gate) claim(id, node uuid.UUID) (grant, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f, waitFor, err := g.admit(id, node)
	if err != nil {
		return grant{}, err
	}
	if g.local[id] {
		waitFor = g.self
	}
	if waitFor != uuid.Nil {
		return grant{holder: waitFor, folder: f}, nil
	}
	g.takeOver(id, node)
	h := &hold{record: id, node: node}
	g.holds[id] = h
	g.signal()
	return grant{hold: h, folder: f}, nil
}

// admit checks a claim of record id by node, and returns the record, and the
// node holding it that the claim waits for, if any. A hold past its takeover
// moment, or node's own, doesn't make it wait.
func (g *Gate) admit(id, node uuid.UUID) (Folder, uuid.UUID, error) {
	if !g.ready {
		return Folder{}, uuid.Nil, errNotReady
	}
	f, ok := g.view.Folders[id]
	if !ok {
		return Folder{}, uuid.Nil, fmt.Errorf("%w: no paired storage %s here", errNotAssigned, id)
	}
	if assigned := g.view.Assigned[f.Container]; assigned != node {
		return Folder{}, uuid.Nil, fmt.Errorf("%w: container %s is on node %s", errNotAssigned, f.Container, assigned)
	}
	if h := g.holds[id]; h != nil && h.node != node && !g.expired(h) {
		return f, h.node, nil
	}
	return f, uuid.Nil, nil
}

// takeOver ends the hold on record id, if any, as node claims it.
func (g *Gate) takeOver(id, node uuid.UUID) {
	h := g.holds[id]
	if h == nil {
		return
	}
	h.ended = errMoved
	if h.node == node {
		h.ended = errHeldAnew
	}
	delete(g.holds, id)
}

// expired reports whether TakeoverAfter has passed since the view first
// showed h's container assigned to another node.
func (g *Gate) expired(h *hold) bool {
	return !h.movedAt.IsZero() && g.clock.Now().Sub(h.movedAt) >= TakeoverAfter
}

// holding returns nil while h holds its record, and its node may call;
// otherwise why not.
func (g *Gate) holding(h *hold) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if h.ended != nil {
		return h.ended
	}
	if g.expired(h) {
		return errMoved
	}
	return nil
}

// callable returns node's hold on record id, and the record, if node may call.
func (g *Gate) callable(id, node uuid.UUID) (grant, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	h := g.holds[id]
	if h == nil || h.node != node || g.expired(h) {
		return grant{}, false
	}
	return grant{hold: h, folder: g.view.Folders[id]}, true
}

// release ends h, if it hasn't ended.
func (g *Gate) release(h *hold) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if h.ended == nil {
		h.ended = errReleased
	}
	if g.holds[h.record] == h {
		delete(g.holds, h.record)
		g.signal()
	}
}

// erasable returns record id if this node may delete its folders now: the
// view marks it for deletion, and no node holds it.
func (g *Gate) erasable(id uuid.UUID) (Folder, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f, ok := g.view.Folders[id]
	switch {
	case !g.ready:
		return Folder{}, errNotReady
	case !ok:
		return Folder{}, fmt.Errorf("storage: no paired storage %s here", id)
	case !f.Erase:
		return Folder{}, fmt.Errorf("storage: paired storage %s isn't marked for deletion", id)
	case g.local[id]:
		return Folder{}, fmt.Errorf("storage: paired storage %s is held by this node", id)
	case g.holds[id] != nil:
		return Folder{}, fmt.Errorf("storage: paired storage %s is held by node %s", id, g.holds[id].node)
	}
	return f, nil
}

// changes returns a channel that closes at the gate's next change, the
// takeover moments included.
func (g *Gate) changes() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.changed
}

// signal closes changed and replaces it. Called with g.mu held.
func (g *Gate) signal() {
	close(g.changed)
	g.changed = make(chan struct{})
}

// signalAfter signals a change once d has passed by the gate's clock. Called
// with g.mu held.
func (g *Gate) signalAfter(d time.Duration) {
	at := g.clock.After(d)
	go func() {
		<-at
		g.mu.Lock()
		defer g.mu.Unlock()
		g.signal()
	}()
}
