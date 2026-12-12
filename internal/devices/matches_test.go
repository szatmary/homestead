package devices

import (
	"testing"

	"github.com/google/uuid"
)

// A share that matches more than one device says how many, and names their
// nodes, each once, sorted.
func TestMatchesNote(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	label := func(id uuid.UUID) string { return map[uuid.UUID]string{a: "node-a", b: "node-b"}[id] }
	if got, want := MatchesNote([]uuid.UUID{b, a, b}, label), "matches 3 devices: node-a, node-b"; got != want {
		t.Errorf("MatchesNote = %q, want %q", got, want)
	}
}
