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
func (c *Core) status() membership.Status {
	priority, ranked := c.view.own()
	return membership.Status{
		Priority: priority,
		Report: membership.Report{
			Tier:     c.tier,
			Eligible: c.eligibility.Eligible(ranked, c.probationPeriod(), c.table.StorePeers()),
		},
	}
}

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

// LeaderClient returns a node client aimed at the leader: every call made
// with client names the leader (transport.WithPeer), and baseURL is the
// leader's address. ok is false when there is no leader, when this node
// leads, or when the leader's address is not known.
func (c *Core) LeaderClient() (client *http.Client, baseURL string, ok bool) {
	leader, ok := c.Leader()
	if !ok || leader == c.id.ID {
		return nil, "", false
	}
	addr, ok := c.addressOf(leader)
	if !ok {
		return nil, "", false
	}
	return &http.Client{Transport: callsTo{node: leader, next: c.client.Transport}}, "https://" + addr, true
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
