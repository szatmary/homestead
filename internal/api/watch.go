package api

import (
	"context"
	"errors"
	"slices"

	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/store"
)

// Watch sends the cluster as it stands, then each change, as public.proto
// states, until the call ends. It wakes as a record of a kind in wakes is
// stored; as the membership table reports a change of the peers that leader
// choice and the skewed pairs follow (OnChange); and every
// membership.Interval. Woken, it takes every wake already pending, so that a
// burst of records costs one view.
//
// Woken, it authenticates the call's credential again (authorize) before it
// reads the view: once the credential is no longer valid, as when its token
// is revoked or its session ended, the stream ends Unauthenticated, and
// sends nothing more. On a ranked follower, that is as the deletion reaches
// the follower's store.
//
// The call's context is the node's, for the run of its tasks it came in
// (daemon.Core): when the node stops, or its role changes, the context ends,
// and Watch with it, with no error, before the node releases its store:
// public.proto lets the stream end at any time. The caller calls Watch
// again, and the node that serves it then, or forwards it, starts over.
// Watch starts no goroutine.
func (s nodesService) Watch(ctx context.Context, _ *pb.NodesServiceWatchRequest, stream pbconnect.NodesServiceWatchServerStream) error {
	// Skew comes from OnChange, not from this tick. The tick is the part of
	// the view the clock drives: the usage that heartbeats bring, the end of
	// a node's probation, and last_heard. changes sends only what differs,
	// so a tick that changes nothing sends nothing.
	wake, stop := newWaiter(s.node, wakes, true)
	defer stop()
	sent, err := s.view()
	if err != nil {
		return err
	}
	if err := stream.Send(&pb.NodesServiceWatchResponse{Event: &pb.NodesServiceWatchResponse_Snapshot{Snapshot: sent.snapshot()}}); err != nil {
		return err
	}
	for {
		if woken, _, err := wake.wait(ctx); !woken || err != nil {
			return err
		}
		if err := authorize(ctx, s.auth, pbconnect.NodesServiceWatchProcedure); err != nil {
			return err
		}
		v, err := s.view()
		if err != nil {
			return err
		}
		for _, e := range changes(sent, v) {
			if err := stream.Send(e); err != nil {
				return err
			}
		}
		sent = v
	}
}

// waiter waits for a reason to read the view of a Watch again.
type waiter struct {
	stored  <-chan store.Record
	kinds   map[store.Kind]bool // the kinds of record whose change wakes it
	tick    clock.Ticker        // every membership.Interval
	table   *membership.Table   // nil: a change of the peers wakes nothing
	changed <-chan struct{}     // the table's next change
}

// newWaiter returns a waiter that wakes as a record of a kind in kinds is
// stored, every membership.Interval, and, if peers, as the membership table
// reports a change of the peers (OnChange); and stop, which ends it.
func newWaiter(node Node, kinds map[store.Kind]bool, peers bool) (w *waiter, stop func()) {
	stored, unsubscribe := node.Store().Subscribe()
	w = &waiter{stored: stored, kinds: kinds, tick: node.Clock().NewTicker(membership.Interval)}
	if peers {
		w.table = node.Table()
		w.changed = w.table.OnChange()
	}
	return w, func() {
		w.tick.Stop()
		unsubscribe()
	}
}

// wait returns once a reason to read the view again has come, and every
// reason already pending with it, so that a burst of records costs one view.
// woken is false when ctx ended first. stored reports whether a record of a
// kind in kinds was among the reasons, as against a tick or a change of the
// peers alone: a caller that settles only for a stored record tells them
// apart by it.
func (w *waiter) wait(ctx context.Context) (woken, stored bool, err error) {
	for !woken {
		select {
		case <-ctx.Done():
			return false, false, nil
		case r, ok := <-w.stored:
			if !ok {
				return false, false, errStoreClosed
			}
			if w.kinds[r.Key.Kind] {
				woken, stored = true, true
			}
		case <-w.changed:
			w.changed = w.table.OnChange()
			woken = true
		case <-w.tick.C():
			woken = true
		}
	}
	for {
		select {
		case r, ok := <-w.stored:
			if !ok {
				return false, false, errStoreClosed
			}
			if w.kinds[r.Key.Kind] {
				stored = true
			}
		case <-w.changed:
			w.changed = w.table.OnChange()
		case <-w.tick.C():
		default:
			return true, stored, nil
		}
	}
}

// errStoreClosed ends a Watch whose node's store closed while the call was
// live: the node drains every call before it releases its store (Node).
var errStoreClosed = errors.New("api: Watch: the store closed while the call was live")

// wakes holds the kinds of record whose change wakes Watch: those a view
// reads, nodes, key wraps, settings, devices and workloads, which name the
// devices; and those a credential names, tokens and sessions. A secret
// wakes nothing.
var wakes = map[store.Kind]bool{
	store.KindNode:     true,
	store.KindKeyWrap:  true,
	store.KindSetting:  true,
	store.KindDevice:   true,
	store.KindWorkload: true,
	store.KindToken:    true,
	store.KindSession:  true,
}

// changes returns the events that bring a caller that holds sent, the view
// it was sent last, to next, in the order public.proto states: node events;
// then leader_id, skew and missing_data_key events; then node_left_id
// events; and last, usage events, for the nodes that changed only in their
// usage.
func changes(sent, next clusterView) []*pb.NodesServiceWatchResponse {
	var events []*pb.NodesServiceWatchResponse
	before := map[string]*pb.Node{}
	for _, n := range sent.nodes {
		before[n.GetId()] = n
	}
	after := map[string]bool{}
	whole := map[string]bool{} // the nodes sent whole, in node events
	for _, n := range next.nodes {
		after[n.GetId()] = true
		if was := before[n.GetId()]; was == nil || !proto.Equal(withoutLive(was), withoutLive(n)) {
			whole[n.GetId()] = true
			events = append(events, &pb.NodesServiceWatchResponse{Event: &pb.NodesServiceWatchResponse_Node{Node: n}})
		}
	}
	if sent.leader != next.leader {
		events = append(events, &pb.NodesServiceWatchResponse{Event: &pb.NodesServiceWatchResponse_LeaderId{LeaderId: next.leader}})
	}
	if !slices.EqualFunc(sent.skewed, next.skewed, func(a, b *pb.SkewedPair) bool { return proto.Equal(a, b) }) {
		events = append(events, &pb.NodesServiceWatchResponse{Event: &pb.NodesServiceWatchResponse_Skew{Skew: &pb.SkewChange{Pairs: next.skewed}}})
	}
	if !slices.Equal(sent.missing, next.missing) {
		events = append(events, &pb.NodesServiceWatchResponse{Event: &pb.NodesServiceWatchResponse_MissingDataKey{MissingDataKey: &pb.MissingDataKeyChange{NodeIds: next.missing}}})
	}
	for _, n := range sent.nodes {
		if !after[n.GetId()] {
			events = append(events, &pb.NodesServiceWatchResponse{Event: &pb.NodesServiceWatchResponse_NodeLeftId{NodeLeftId: n.GetId()}})
		}
	}
	for _, n := range next.nodes {
		if whole[n.GetId()] || proto.Equal(before[n.GetId()].GetUsage(), n.GetUsage()) {
			continue
		}
		events = append(events, &pb.NodesServiceWatchResponse{Event: &pb.NodesServiceWatchResponse_Usage{Usage: &pb.UsageChange{
			NodeId:       n.GetId(),
			Usage:        n.GetUsage(),
			ReportedTime: n.GetReportedTime(),
		}}})
	}
	return events
}

// withoutLive returns a copy of n without the three fields that a node
// event does not report each change of (public.proto): usage and
// reported_time, which usage events carry, and last_heard.
func withoutLive(n *pb.Node) *pb.Node {
	n = proto.CloneOf(n)
	n.Usage, n.ReportedTime, n.LastHeard = nil, nil, nil
	return n
}
