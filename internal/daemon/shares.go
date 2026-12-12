package daemon

import (
	"cmp"
	"maps"
	"slices"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// ShareLogins is join.Deps.ShareLogins: how a node logs in to each share in
// the store this node holds, with its password opened by this node's
// keyring, in order of ID. A share whose password doesn't open here is left
// out: this node's own reload logs it (reloadWorkloads).
func (c *Core) ShareLogins() ([]*pb.ShareLogin, error) {
	h := c.requireStore("ShareLogins")
	logins, _, err := h.keyring.ShareLogins(h.store)
	if err != nil {
		return nil, err
	}
	out := slices.Collect(maps.Values(logins))
	slices.SortFunc(out, func(a, b *pb.ShareLogin) int { return cmp.Compare(a.GetId(), b.GetId()) })
	return out, nil
}
