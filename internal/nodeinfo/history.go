package nodeinfo

import (
	"slices"
	"sync"

	"github.com/google/uuid"
)

// historyLen is how many samples are kept per node.
const historyLen = 720

// History keeps the most recent historyLen samples for each node. Each node's
// buffer is allocated once at full size, so adding a sample never reallocates.
type History struct {
	mu      sync.Mutex
	samples map[uuid.UUID][]Usage
}

func NewHistory() *History {
	return &History{samples: map[uuid.UUID][]Usage{}}
}

// Add appends u to the node's history, dropping it when its At is not after
// the newest sample's: a repeated report of the same sample, or an older one
// that arrived late, as a heartbeat's reply and an inbound heartbeat can. So
// the history stays in order, and Latest never goes backwards. Once the
// history is full, the oldest sample makes room. The history keeps u's
// slices; the caller must not change them afterwards.
func (h *History) Add(node uuid.UUID, u Usage) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.samples[node]
	if n := len(s); n > 0 && !u.At.After(s[n-1].At) {
		return
	}
	switch len(s) {
	case 0:
		s = make([]Usage, 0, historyLen)
	case historyLen:
		copy(s, s[1:])
		s = s[:historyLen-1]
	}
	h.samples[node] = append(s, u)
}

// Get returns a copy of the node's samples, oldest first. The copy shares no
// memory with the history.
func (h *History) Get(node uuid.UUID) []Usage {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.samples[node]
	out := make([]Usage, len(s))
	for i, u := range s {
		out[i] = u.clone()
	}
	return out
}

// Latest returns a copy of the node's newest sample, and ok false if the
// history holds none of the node's. The copy shares no memory with the
// history.
func (h *History) Latest(node uuid.UUID) (u Usage, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.samples[node]
	if len(s) == 0 {
		return Usage{}, false
	}
	return s[len(s)-1].clone(), true
}

// Forget drops every sample of the node, as when it is removed from the
// cluster.
func (h *History) Forget(node uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.samples, node)
}

// clone returns u with slices of its own.
func (u Usage) clone() Usage {
	u.Disks = slices.Clone(u.Disks)
	u.Sensors.FanRPM = slices.Clone(u.Sensors.FanRPM)
	u.Sensors.Drives = slices.Clone(u.Sensors.Drives)
	u.Pools = slices.Clone(u.Pools)
	return u
}
