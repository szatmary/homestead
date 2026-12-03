package nodeinfo

import (
	"sync"

	"github.com/google/uuid"
)

// HistoryLen is how many samples are kept per node.
const HistoryLen = 720

// History keeps the most recent HistoryLen samples for each node.
type History struct {
	mu      sync.Mutex
	samples map[uuid.UUID][]Usage
}

func NewHistory() *History {
	return &History{samples: map[uuid.UUID][]Usage{}}
}

// Add appends u to the node's history, dropping it when its At equals the
// newest sample's (a repeated report of the same sample).
func (h *History) Add(node uuid.UUID, u Usage) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.samples[node]
	if n := len(s); n > 0 && s[n-1].At.Equal(u.At) {
		return
	}
	s = append(s, u)
	if len(s) > HistoryLen {
		s = append([]Usage(nil), s[len(s)-HistoryLen:]...)
	}
	h.samples[node] = s
}

// Get returns a copy of the node's samples, oldest first.
func (h *History) Get(node uuid.UUID) []Usage {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Usage(nil), h.samples[node]...)
}
