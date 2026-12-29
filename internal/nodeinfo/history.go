package nodeinfo

import (
	"sync"

	"github.com/google/uuid"
)

// historyLen is how many samples are kept per node.
const historyLen = 720

// History keeps, for each node, the Usage of its most recent historyLen
// samples, and the Details of the latest alone.
type History struct {
	mu    sync.Mutex
	nodes map[uuid.UUID]*nodeHistory
}

// nodeHistory is what a History keeps of one node, once it has a sample.
type nodeHistory struct {
	// usage is oldest first, and never empty. Its buffer is allocated once at
	// full size, so adding a sample never reallocates.
	usage  []Usage
	latest Details // of the last of usage
}

func NewHistory() *History {
	return &History{nodes: map[uuid.UUID]*nodeHistory{}}
}

// Add appends s to the node's history, dropping it when its At is not after
// the newest sample's: a repeated report of the same sample, or an older one
// that arrived late, as a heartbeat's reply and an inbound heartbeat can. So
// the history stays in order, and Latest never goes backwards. Once the
// history is full, the oldest sample makes room. The history keeps s's
// slices and map; the caller must not change them afterwards.
func (h *History) Add(node uuid.UUID, s Sample) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := h.nodes[node]
	switch {
	case n == nil:
		n = &nodeHistory{usage: make([]Usage, 0, historyLen)}
		h.nodes[node] = n
	case !s.At.After(n.usage[len(n.usage)-1].At):
		return
	case len(n.usage) == historyLen:
		copy(n.usage, n.usage[1:])
		n.usage = n.usage[:historyLen-1]
	}
	n.usage = append(n.usage, s.Usage)
	n.latest = s.Details
}

// Get returns a copy of the Usage of the node's samples, oldest first. The copy shares no
// memory with the history.
func (h *History) Get(node uuid.UUID) []Usage {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := h.nodes[node]
	if n == nil {
		return nil
	}
	out := make([]Usage, len(n.usage))
	for i, u := range n.usage {
		out[i] = u.clone()
	}
	return out
}

// Latest returns a copy of the node's newest sample, and ok false if the
// history holds none of the node's. The copy shares no memory with the
// history.
func (h *History) Latest(node uuid.UUID) (s Sample, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := h.nodes[node]
	if n == nil {
		return Sample{}, false
	}
	return Sample{n.usage[len(n.usage)-1], n.latest}.Clone(), true
}

// Forget drops every sample of the node, as when it is removed from the
// cluster.
func (h *History) Forget(node uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.nodes, node)
}
