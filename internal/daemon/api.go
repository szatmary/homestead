package daemon

import (
	"fmt"
	"net"
	"net/http"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/api"
)

// mountAPI serves the public API (api.Mount) on mux, the public mux of a run
// of this node's tasks that holds h, the store this node holds, or nil on a
// worker.
func (c *Core) mountAPI(mux *http.ServeMux, h *holding) {
	port, err := listenPort(c.cfg.ListenAddr)
	if err != nil {
		panic("daemon: Config.check accepted a ListenAddr with no port: " + err.Error())
	}
	api.Mount(mux, api.Config{
		Node:    apiNode{Core: c, holds: h != nil},
		Auth:    c.auth,
		Joins:   c.joins,
		History: c.history,
		Errors: api.Errors{
			NoLeader:           ErrNoLeader,
			NotLeader:          ErrNotLeader,
			InvalidChange:      ErrInvalidChange,
			NotApproved:        ErrNotApproved,
			LastEligible:       ErrLastEligible,
			HandoffTimeout:     ErrHandoffTimeout,
			HandoffUnconfirmed: ErrHandoffUnconfirmed,
		},
		Port: port,
		Log:  c.cfg.Log,
	})
}

// listenPort returns the port of addr, a ListenAddr: the port this node's
// own web page is at.
func listenPort(addr string) (string, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", err
	}
	if port == "" {
		return "", fmt.Errorf("%q names no port", addr)
	}
	return port, nil
}

// apiNode is this node as the public API runs on it (api.Node), for one run
// of its tasks, which holds a store or not, as holds says.
type apiNode struct {
	*Core
	holds bool
}

// HoldsStore reports whether the run holds a store: a role change, which
// would change it, ends the run first.
func (n apiNode) HoldsStore() bool { return n.holds }

func (n apiNode) UpdateMember(id uuid.UUID, name *string, priority *pb.Priority) error {
	return n.Core.UpdateMember(id, MemberChange{Name: name, Priority: priority})
}
