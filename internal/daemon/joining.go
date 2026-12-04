package daemon

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/transport"
)

// browseWindow is how long a join with no address looks for clusters on the
// local network (spec §10, "Discovery").
const browseWindow = 3 * time.Second

var (
	// errNoDiscovery refuses a join with no address until discovery is built
	// (Task 18): Config.Discoverer is nil.
	errNoDiscovery = errors.New("daemon: join: give an address: LAN discovery is not built yet")
	// errNoClusterFound means a join with no address found no cluster on the
	// local network.
	errNoClusterFound = errors.New("daemon: join: no cluster answered on the local network: give an address")
	// errBadAddress means a join was given an address that is not a node's,
	// host:port (transport.ParseNodeAddr).
	errBadAddress = errors.New("daemon: join: the address is not one")
)

// join is LocalService.Join: it joins this uninitialized node to a cluster
// (join.Join), named after the machine's hostname, and sends each message of
// the call's stream with send: the clusters found, if a join with no address
// finds more than one, or the join's codes, and then its outcome. The
// daemon is Joining for as long as the call lasts; a member once the node is
// approved, and uninitialized again otherwise.
//
// A caller that goes away, which ends ctx, abandons the join: join.Join
// deletes what it wrote. Its files decide the daemon's state once it ends,
// so a node whose approval was saved as the caller went away is a member,
// as its cluster records it. A restart of the daemon ends the call too: the
// daemon deletes what the join wrote as it starts (abandonInterruptedJoin).
func (d *Daemon) join(ctx context.Context, addr string, send func(*pb.LocalServiceJoinResponse) error) error {
	d.mu.Lock()
	if d.state != Uninitialized {
		defer d.mu.Unlock()
		return stateError{call: "join", state: d.state, want: Uninitialized}
	}
	d.state = Joining
	d.mu.Unlock()

	core, outcome, err := d.joinCluster(ctx, addr, send)
	d.mu.Lock()
	if core != nil {
		d.become(core)
	} else {
		d.state = Uninitialized
	}
	d.mu.Unlock()
	if err != nil || outcome == nil {
		return err
	}
	return send(&pb.LocalServiceJoinResponse{Event: &pb.LocalServiceJoinResponse_Outcome{Outcome: outcome}})
}

// joinCluster runs a join through the member at addr, or, with no address,
// through the one cluster that discovery finds, and returns the member the
// node became, if it did, and the join's outcome, which join sends once the
// daemon's state follows it. A join with no address that finds several
// clusters sends their list, and returns neither.
func (d *Daemon) joinCluster(ctx context.Context, addr string, send func(*pb.LocalServiceJoinResponse) error) (*Core, *pb.JoinOutcome, error) {
	if addr == "" {
		clusters, err := d.discover(ctx)
		if err != nil {
			return nil, nil, err
		}
		if len(clusters) > 1 {
			found := &pb.LocalServiceJoinResponse_ClustersFound{ClustersFound: &pb.ClustersFound{Clusters: clusters}}
			return nil, nil, send(&pb.LocalServiceJoinResponse{Event: found})
		}
		addr = clusters[0].GetAddress()
	}
	addr, err := transport.ParseNodeAddr(addr)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errBadAddress, err)
	}

	ctx, abandon := context.WithCancel(ctx)
	defer abandon()
	progress, err := join.Join(ctx, join.Config{
		Dir:      d.cfg.DataDir,
		Name:     d.cfg.Hostname,
		Hostname: d.cfg.Hostname,
		Addr:     addr,
		Facts:    d.cfg.Facts,
		Dialer:   d.cfg.Dialer,
		Clock:    d.cfg.Clock,
		Log:      d.cfg.Log,
	})
	if err != nil {
		return nil, nil, err
	}
	last, sendErr := d.follow(progress, send, abandon)

	core, err := NewCore(d.cfg)
	if err != nil {
		err = fmt.Errorf("daemon: join: load the node the join left: %w", err)
		d.fail(err)
		return nil, nil, err
	}
	switch {
	case core.id != nil:
		return core, &pb.JoinOutcome{State: pb.JoinState_JOIN_STATE_APPROVED}, d.reachVia(core, last, addr)
	case last.State == pb.JoinState_JOIN_STATE_REJECTED:
		return nil, &pb.JoinOutcome{State: pb.JoinState_JOIN_STATE_REJECTED, Reason: last.Reason}, nil
	case sendErr != nil:
		return nil, nil, sendErr
	case ctx.Err() != nil:
		return nil, nil, ctx.Err()
	case last.Err == nil:
		return nil, nil, fmt.Errorf("daemon: join: the join ended with no outcome, its last report %v", last.State)
	}
	return nil, nil, last.Err
}

// follow sends each new code of a join's progress with send, and returns
// the join's last progress, its outcome, once the join has ended. A send
// that fails, as when the caller went away, abandons the join: its error is
// returned, once the join has ended.
func (d *Daemon) follow(progress <-chan join.Progress, send func(*pb.LocalServiceJoinResponse) error, abandon context.CancelFunc) (last join.Progress, sendErr error) {
	var code string
	for p := range progress {
		last = p
		if p.Err != nil {
			d.cfg.Log.Info("join: a problem", "state", p.State, "err", p.Err)
		}
		if p.Code == "" || p.Code == code || sendErr != nil {
			continue
		}
		code = p.Code
		if sendErr = send(&pb.LocalServiceJoinResponse{Event: &pb.LocalServiceJoinResponse_Code{Code: code}}); sendErr != nil {
			abandon()
		}
	}
	return last, sendErr
}

// reachVia gives a node that joined through the member at addr that
// member's address: it knows no other, and reaches the cluster through it.
// A node whose join's outcome was lost, as its caller went away, knows not
// which member it joined through, and waits for its cluster to reach it.
func (d *Daemon) reachVia(core *Core, last join.Progress, addr string) error {
	if last.State != pb.JoinState_JOIN_STATE_APPROVED {
		d.cfg.Log.Warn("this node's join was approved as its caller went away, so it knows no member's address: it waits for a member to reach it", "via", addr)
		return nil
	}
	if err := core.Table().Hint(membership.PeerAddr{ID: last.Via, Addr: addr}); err != nil {
		return fmt.Errorf("daemon: join: %w", err)
	}
	return nil
}

// discover looks for clusters on the local network for browseWindow, or
// until the Discoverer stops, and returns one member's address of each,
// ordered by fingerprint. Finding none is errNoClusterFound.
func (d *Daemon) discover(ctx context.Context) ([]*pb.FoundCluster, error) {
	if d.cfg.Discoverer == nil {
		return nil, errNoDiscovery
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	found, err := d.cfg.Discoverer.Browse(ctx)
	if err != nil {
		return nil, fmt.Errorf("daemon: join: look for clusters on the local network: %w", err)
	}
	window := d.cfg.Clock.After(browseWindow)
	addrs := map[string]string{} // by fingerprint: the first member found
	for browsing := true; browsing; {
		select {
		case a, ok := <-found:
			if !ok {
				browsing = false
			} else if _, seen := addrs[a.Cluster]; !seen {
				addrs[a.Cluster] = a.Addr
			}
		case <-window:
			browsing = false
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if len(addrs) == 0 {
		return nil, errNoClusterFound
	}
	clusters := make([]*pb.FoundCluster, 0, len(addrs))
	for _, fingerprint := range slices.Sorted(maps.Keys(addrs)) {
		clusters = append(clusters, &pb.FoundCluster{CaFingerprint: fingerprint, Address: addrs[fingerprint]})
	}
	return clusters, nil
}
