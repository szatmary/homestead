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
	// errNoClusterFound means a join with no address found no cluster on the
	// local network.
	errNoClusterFound = errors.New("daemon: join: no cluster answered on the local network: give an address")
	// errBadAddress means a join was given an address that is not a node's,
	// host:port (transport.ParseNodeAddr).
	errBadAddress = errors.New("daemon: join: the address is not one")
)

// join is LocalService.Join: it joins this uninitialized node to a cluster
// (join.Join), named after the machine's hostname, and sends each message of
// the call's stream with send: the join's codes and the problems it works
// around (follow), then its outcome, APPROVED once the member's port accepts
// connections (Core.awaitPort), as the run loop runs it; or, if a join with
// no address finds more than one cluster, their list alone. The daemon is
// Joining until the call's last message, the outcome or the list: a member
// once the node is approved, and uninitialized again otherwise. It sends that
// message only once its state has followed it, so a caller that acts on it,
// as the command-line tool exits, finds the state that it reports.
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

	core, end, err := d.joinCluster(ctx, addr, send)
	d.mu.Lock()
	if core != nil {
		d.become(core)
	} else {
		d.state = Uninitialized
	}
	d.mu.Unlock()
	if err != nil || end == nil {
		return err
	}
	if core != nil {
		if err := core.awaitPort(ctx); err != nil {
			return err
		}
	}
	return send(end)
}

// outcomeMessage is the message that ends a join with outcome.
func outcomeMessage(outcome *pb.JoinOutcome) *pb.LocalServiceJoinResponse {
	return &pb.LocalServiceJoinResponse{Event: &pb.LocalServiceJoinResponse_Outcome{Outcome: outcome}}
}

// joinCluster runs a join through the member at addr, or, with no address,
// through the one cluster that discovery finds. It returns the member the
// node became, if it did, and the call's last message, which join sends once
// the daemon's state follows it: the join's outcome, or, for a join with no
// address that finds several clusters, their list.
func (d *Daemon) joinCluster(ctx context.Context, addr string, send func(*pb.LocalServiceJoinResponse) error) (*Core, *pb.LocalServiceJoinResponse, error) {
	if addr == "" {
		clusters, err := d.discover(ctx)
		if err != nil {
			return nil, nil, err
		}
		if len(clusters) > 1 {
			found := &pb.LocalServiceJoinResponse_ClustersFound{ClustersFound: &pb.ClustersFound{Clusters: clusters}}
			return nil, &pb.LocalServiceJoinResponse{Event: found}, nil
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
		Dir:       d.cfg.DataDir,
		Name:      d.cfg.Hostname,
		Hostname:  d.cfg.Hostname,
		Addr:      addr,
		Facts:     d.cfg.Facts,
		Podman:    join.PodmanOf(d.cfg.Engine.Checks(ctx)),
		DataLevel: d.cfg.DataLevel,
		Dialer:    d.cfg.Dialer,
		Clock:     d.cfg.Clock,
		Log:       d.cfg.Log,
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
		return core, outcomeMessage(d.approved(core, last, addr)), nil
	case last.State == pb.JoinState_JOIN_STATE_REJECTED:
		return nil, outcomeMessage(&pb.JoinOutcome{State: pb.JoinState_JOIN_STATE_REJECTED, Reason: last.Reason}), nil
	case sendErr != nil:
		return nil, nil, sendErr
	case ctx.Err() != nil:
		return nil, nil, ctx.Err()
	case last.Err == nil:
		return nil, nil, fmt.Errorf("daemon: join: the join ended with no outcome, its last report %v", last.State)
	}
	return nil, nil, last.Err
}

// follow sends with send each new code of a join's progress, and each
// problem that the join works around, by calling again, when it first
// happens, and again whenever it changes: a retry that meets the same
// problem sends nothing new, and logs nothing new. A problem that comes back
// after the join went on without one has changed. It returns the join's last
// progress, its outcome, once the join has ended; the outcome's error is the
// call's, logged once, as the join's end. A send that fails, as when the
// caller went away, abandons the join: its error is returned, once the join
// has ended.
func (d *Daemon) follow(progress <-chan join.Progress, send func(*pb.LocalServiceJoinResponse) error, abandon context.CancelFunc) (last join.Progress, sendErr error) {
	var code, problem string // the last of each sent; problem is "" while the join goes on without one
	for p := range progress {
		last = p
		var news []*pb.LocalServiceJoinResponse
		if p.Code != "" && p.Code != code {
			code = p.Code
			news = append(news, &pb.LocalServiceJoinResponse{Event: &pb.LocalServiceJoinResponse_Code{Code: code}})
		}
		switch {
		case p.Outcome:
			if p.Err != nil {
				d.cfg.Log.Info("join: the join ended", "state", p.State, "err", p.Err)
			}
		case p.Err == nil:
			problem = ""
		case p.Err.Error() != problem:
			problem = p.Err.Error()
			d.cfg.Log.Info("join: a problem: the join keeps trying", "state", p.State, "err", p.Err)
			news = append(news, &pb.LocalServiceJoinResponse{Event: &pb.LocalServiceJoinResponse_Problem{Problem: problem}})
		}
		for _, msg := range news {
			if sendErr != nil {
				break
			}
			if sendErr = send(msg); sendErr != nil {
				abandon()
			}
		}
	}
	return last, sendErr
}

// approved returns the outcome of a join, through the member at addr, that
// made core a member: APPROVED, whatever follows. It gives core that
// member's address, last's Via: the node knows no other, and reaches the
// cluster through it. A node that cannot, as one whose join's outcome was
// lost as its caller went away, which knows not which member it joined
// through, has joined all the same: it waits for a member to reach it, and
// the outcome's reason says why, which the daemon logs at Warn.
func (d *Daemon) approved(core *Core, last join.Progress, addr string) *pb.JoinOutcome {
	outcome := &pb.JoinOutcome{State: pb.JoinState_JOIN_STATE_APPROVED}
	var problem string
	if last.State != pb.JoinState_JOIN_STATE_APPROVED {
		problem = "this node's join was approved as its caller went away, so it knows not which member it joined through"
	} else if err := core.Table().Hint(membership.PeerAddr{ID: last.Via, Addr: addr}); err != nil {
		problem = fmt.Sprintf("this node could not note the address of the member it joined through: %v", err)
	}
	if problem != "" {
		outcome.Reason = problem + ": it waits for a member to reach it"
		d.cfg.Log.Warn(outcome.Reason, "via", addr)
	}
	return outcome
}

// discover looks for clusters on the local network for browseWindow, or
// until the browse ends, and returns one member's address of each, ordered
// by fingerprint. Finding none is errNoClusterFound.
func (d *Daemon) discover(ctx context.Context) ([]*pb.FoundCluster, error) {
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
