package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// Every member keeps the last address it knew for each peer in peers.json,
// and starts by calling them (spec §6, §10). Without it, a node that
// restarts knows no peer's address, and nodes that all restart at once, as
// after a power cut, could never find each other.

// hintCachedPeers gives the table the addresses peers.json holds. The member
// view must be set: the table keeps only members' addresses.
func (c *Core) hintCachedPeers() error {
	peers, err := nodefiles.LoadPeers(c.cfg.DataDir)
	if err != nil {
		return fmt.Errorf("daemon: the peer addresses: %w", err)
	}
	for _, p := range peers {
		if err := c.table.Hint(membership.PeerAddr{ID: p.ID, Addr: p.Addr}); err != nil {
			return fmt.Errorf("daemon: the peer addresses in %s: %w", nodefiles.PeersPath(c.cfg.DataDir), err)
		}
	}
	return nil
}

// savePeers saves the table's known addresses as peers.json each time they
// change, until ctx ends. A save that fails is logged at Error, once until
// its error changes, and tried again at the next change: the node runs on,
// and would start again from the addresses last saved.
func (c *Core) savePeers(ctx context.Context) error {
	failures := failurelog.New[struct{}](c.cfg.Log, slog.LevelError, "")
	var saved []membership.PeerAddr
	for {
		changed := c.table.AddrsChanged()
		if known := c.table.KnownAddrs(); !slices.Equal(known, saved) {
			peers := make([]nodefiles.Peer, len(known))
			for i, p := range known {
				peers[i] = nodefiles.Peer{ID: p.ID, Addr: p.Addr}
			}
			if err := nodefiles.SavePeers(c.cfg.DataDir, peers); err != nil {
				failures.Failed(struct{}{}, "saving this node's peer addresses failed: it runs on, and would start again from the addresses last saved", err)
			} else {
				failures.Recovered(struct{}{}, "saving this node's peer addresses works again")
				saved = known
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		}
	}
}
