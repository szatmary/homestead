package daemon

import (
	"cmp"
	"slices"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
)

// ShareLoginsFor is join.Deps.ShareLoginsFor: how node logs in to each share
// that a container assigned to it uses, by the store this node holds, with
// its password opened by this node's keyring, in order of ID. No other
// share's password goes to the node. A share whose password doesn't open
// here is left out: this node's own reload logs it (reloadWorkloads).
func (c *Core) ShareLoginsFor(node uuid.UUID) ([]*pb.ShareLogin, error) {
	h := c.requireStore("ShareLoginsFor")
	ws, err := records.Workloads(h.store)
	if err != nil {
		return nil, err
	}
	as, err := records.Assignments(h.store)
	if err != nil {
		return nil, err
	}
	logins, _, err := h.keyring.ShareLogins(h.store)
	if err != nil {
		return nil, err
	}
	var out []*pb.ShareLogin
	for _, s := range assignedTo(node, ws, as) {
		for _, r := range s.Remote {
			if l, ok := logins[r.Share]; ok && !slices.Contains(out, l) {
				out = append(out, l)
			}
		}
	}
	slices.SortFunc(out, func(a, b *pb.ShareLogin) int { return cmp.Compare(a.GetId(), b.GetId()) })
	return out, nil
}
