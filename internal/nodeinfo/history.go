package nodeinfo

import (
	"slices"
	"sync"

	"github.com/google/uuid"
)

// HistoryLen is how many samples are kept per node.
const HistoryLen = 720

// History keeps the most recent HistoryLen samples for each node. Each node's
// buffer is allocated once at full size, so adding a sample never reallocates.
type History struct {
	mu      sync.Mutex
	samples map[uuid.UUID][]Usage
}

func NewHistory() *History {
	return &History{samples: map[uuid.UUID][]Usage{}}
}

// Add appends u to the node's history, dropping it when its At equals the
// newest sample's (a repeated report of the same sample). Once the history
// is full, the oldest sample makes room. The history keeps u's Disks slice;
// the caller must not change it afterwards.
func (h *History) Add(node uuid.UUID, u Usage) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.samples[node]
	if n := len(s); n > 0 && s[n-1].At.Equal(u.At) {
		return
	}
	switch len(s) {
	case 0:
		s = make([]Usage, 0, HistoryLen)
	case HistoryLen:
		copy(s, s[1:])
		s = s[:HistoryLen-1]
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
		u.Disks = slices.Clone(u.Disks)
		out[i] = u
	}
	return out
}
