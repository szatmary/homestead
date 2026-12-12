package devices

import (
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
)

// MatchesNote says that a share matches the devices on the nodes where, one
// entry per device, as Locate gives them: how many, and the nodes' names,
// as label gives them, each once, sorted.
func MatchesNote(where []uuid.UUID, label func(uuid.UUID) string) string {
	var names []string
	for _, id := range where {
		names = append(names, label(id))
	}
	slices.Sort(names)
	return fmt.Sprintf("matches %d devices: %s", len(where), strings.Join(slices.Compact(names), ", "))
}
