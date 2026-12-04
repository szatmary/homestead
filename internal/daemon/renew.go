package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/transport"
)

// renewalInterval is how often a running node looks whether its
// certificates need renewing, beside when it starts (spec §9).
const renewalInterval = time.Hour

// renewCerts renews this node's certificates whenever they need it
// (renewalDue), until ctx ends. It looks when the node starts and every
// renewalInterval. A renewal that fails is tried again after
// membership.Interval, until one works; the failures are logged at Warn when
// they start or their error changes, and the renewal that works at Info. A
// peer refusing this node as removed (transport.ErrRemoved) is an error,
// which stops the node, as the heartbeat runner's is.
func (c *Core) renewCerts(ctx context.Context) error {
	look := c.cfg.Clock.NewTicker(renewalInterval)
	defer look.Stop()
	for {
		// A look is due now: the node has just started, the look ticker
		// fired, or the renewal that failed is to be tried again.
		var retry <-chan time.Time // nil, which never fires, unless this renewal fails
		err := c.renewIfDue(ctx)
		switch {
		case err == nil:
			c.renewals.recovered(struct{}{}, "renewing this node's certificates works again")
		case errors.Is(err, transport.ErrRemoved):
			return err
		case ctx.Err() != nil:
			return nil
		default:
			c.renewals.failed(struct{}{}, "renewing this node's certificates failed; trying again", err)
			retry = c.cfg.Clock.After(membership.Interval)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-look.C():
		case <-retry:
		}
	}
}

// renewIfDue renews this node's certificates if they need it.
func (c *Core) renewIfDue(ctx context.Context) error {
	due, err := c.renewalDue()
	if err != nil || !due {
		return err
	}
	return c.renew(ctx)
}

// renewalDue reports whether this node's certificates need renewing: two
// thirds of the lifetime of either has passed (ca.NeedsRenewal), as it has of
// a certificate that expired while the node was off, or either does not name
// the machine's hostname, which has changed.
func (c *Core) renewalDue() (bool, error) {
	held := c.certs.Load().pem
	for _, f := range []struct {
		file    string
		certPEM []byte
	}{{"node.crt", held.Node}, {"web.crt", held.Web}} {
		old, err := ca.NeedsRenewal(f.certPEM, c.cfg.Clock.Now())
		if err != nil {
			return false, fmt.Errorf("daemon: %s: %w", f.file, err)
		}
		names, err := ca.NamesHostname(f.certPEM, c.cfg.Hostname)
		if err != nil {
			return false, fmt.Errorf("daemon: %s: %w", f.file, err)
		}
		if old || !names {
			return true, nil
		}
	}
	return false, nil
}

// renew renews this node's node and web certificates together, naming the
// machine's hostname, installs them, and logs that at Info.
func (c *Core) renew(ctx context.Context) error {
	certs, err := c.renewed(ctx)
	if err != nil {
		return err
	}
	if err := c.install(certs); err != nil {
		return err
	}
	c.cfg.Log.Info("this node's certificates are renewed", "hostname", c.cfg.Hostname)
	return nil
}

// renewed returns this node's new certificates. The leader issues its own
// (join.Server.Reissue); any other node asks the leader (join.Renew),
// starting from the leader if it knows it, and then every member whose
// address it knows: a node whose certificate expired cannot heartbeat, and
// learns the leader only from a member that names it.
func (c *Core) renewed(ctx context.Context) (nodefiles.Certs, error) {
	if c.IsLeader() {
		certs, err := c.joins.Reissue(c.id.ID, c.cfg.Hostname)
		if err != nil {
			return nodefiles.Certs{}, fmt.Errorf("daemon: renew this node's certificates, as the leader: %w", err)
		}
		return certs, nil
	}
	held := c.certs.Load().pem
	return join.Renew(ctx, join.Renewal{
		ID:       c.id.ID,
		WebKey:   &c.id.WebKey.PublicKey,
		Hostname: c.cfg.Hostname,
		CAPEM:    held.CA,
		WebCAPEM: held.WebCA,
		Members:  c.view.lookup,
		Now:      c.cfg.Clock.Now,
		Peers:    c.renewalPeers(),
		Client:   c.peerClient,
	})
}

// renewalPeers are the members renew asks: the leader, if this node knows it
// and its address, then every member whose address the table knows.
func (c *Core) renewalPeers() []membership.PeerAddr {
	var peers []membership.PeerAddr
	if leader, addr, ok := c.LeaderAddr(); ok && addr != "" {
		peers = append(peers, membership.PeerAddr{ID: leader, Addr: addr})
	}
	return append(peers, c.table.KnownAddrs()...)
}
