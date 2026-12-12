package daemon

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/transport"
)

// status returns this node's Status as leader choice uses it: its recorded
// priority, its tier, and whether it is eligible (spec §12). The priority,
// and whether the node is ranked, come from one reading of the member view.
// A worker is never eligible, whatever its member list says of its priority:
// it holds no store to lead from, and a change of its priority, which would
// give it one, is not yet taken up (followMembers).
func (c *Core) status() membership.Status {
	priority, ranked := c.view.own()
	return membership.Status{
		Priority: priority,
		Report: membership.Report{
			Tier:     c.tier,
			Eligible: c.holdsStore() && c.eligibility.Eligible(ranked, c.probationPeriod(), c.table.StorePeers()),
		},
	}
}

// Eligible reports whether this node may lead now, as its heartbeats say
// (spec §12, "Eligibility and probation"; status).
func (c *Core) Eligible() bool { return c.requireMember("Eligible").status().Eligible }

// Leader returns the node that leads, as this node sees it now; ok is false
// when no node is eligible.
func (c *Core) Leader() (uuid.UUID, bool) {
	return c.requireMember("Leader").table.Leader(c.status())
}

// IsLeader reports whether this node leads.
func (c *Core) IsLeader() bool {
	leader, ok := c.Leader()
	return ok && leader == c.id.ID
}

// Ranked reports whether this node may lead: it is an approved member whose
// priority is not NEVER.
func (c *Core) Ranked() bool {
	_, ranked := c.requireMember("Ranked").view.own()
	return ranked
}

// LeaderAddr returns the node that leads, as this node sees it now, and the
// address the table knows for it, which is empty if it knows none, as for
// this node itself. ok is false when no node is eligible.
func (c *Core) LeaderAddr() (leader uuid.UUID, addr string, ok bool) {
	leader, ok = c.Leader()
	if !ok {
		return uuid.Nil, "", false
	}
	addr, _ = c.addressOf(leader)
	return leader, addr, true
}

// LeaderClient returns a node client aimed at the leader (clientTo). ok is
// false when there is no leader, when this node leads, or when the leader's
// address is not known.
func (c *Core) LeaderClient() (client *http.Client, baseURL string, ok bool) {
	leader, ok := c.Leader()
	if !ok {
		return nil, "", false
	}
	return c.clientTo(leader)
}

// clientTo returns a node client aimed at node id: every call made with
// client names it (transport.WithPeer), and baseURL is its address. ok is
// false when id is this node, or when its address is not known.
func (c *Core) clientTo(id uuid.UUID) (client *http.Client, baseURL string, ok bool) {
	addr, known := c.addressOf(id)
	if id == c.id.ID || !known {
		return nil, "", false
	}
	return &http.Client{Transport: callsTo{node: id, next: c.client.Transport}}, "https://" + addr, true
}

// addressOf returns the address the table knows for node id.
func (c *Core) addressOf(id uuid.UUID) (string, bool) {
	for _, p := range c.table.KnownAddrs() {
		if p.ID == id {
			return p.Addr, true
		}
	}
	return "", false
}

// callsTo is a RoundTripper that names node as the node each call is meant
// for, and sends it through next, a node client's.
type callsTo struct {
	node uuid.UUID
	next http.RoundTripper
}

func (t callsTo) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.next.RoundTrip(req.WithContext(transport.WithPeer(req.Context(), t.node)))
}
