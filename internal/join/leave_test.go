package join_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/transport"
)

// The renewing fixture serves Leave too: its leader, and a node, the asker,
// that leaves through it.

// A member that does not lead refuses Leave, naming the leader, and Leave
// asks the leader next, which records the calling node as REMOVED.
func TestLeaveAsksTheLeaderThatARefusalNames(t *testing.T) {
	r := newRenewing(t)
	follower := r.follower(t, r.leader.ID, r.leaderAddr, true)
	_, err := peerClient(t, r.asker, follower.Addr).Leave(transport.WithPeer(t.Context(), follower.ID), &pb.LeaveRequest{})
	if nl, ok := join.AsNotLeader(err); !ok || nl.Leader != r.leader.ID || nl.Addr != r.leaderAddr {
		t.Fatalf("Leave on a member that does not lead = %v; want a refusal naming the leader", err)
	}

	var called calls
	if err := join.Leave(t.Context(), r.asker.ID, false, []membership.PeerAddr{follower}, called.client(t, r.asker)); err != nil {
		t.Fatal(err)
	}
	if want := []string{follower.Addr, r.leaderAddr}; !reflect.DeepEqual(called.called(), want) {
		t.Errorf("Leave called %v, want %v", called.called(), want)
	}
	if n, ok, err := records.Node(r.core.Store(), r.asker.ID); err != nil || !ok || n.GetState() != pb.NodeState_NODE_STATE_REMOVED {
		t.Fatalf("the leader records the node that left as %v (%v, %v), want REMOVED", n.GetState(), ok, err)
	}
}

// A node whose record turns REMOVED after the leader's peer checks let its
// Leave in, and before the leader removes it, as when the user removes it
// on the web page as it leaves, has left all the same: the leader answers
// its Leave as a removal it made, OK.
func TestLeaveOfANodeRemovedMeanwhileCompletes(t *testing.T) {
	r := newRenewing(t)
	// The leader's store records the asker as REMOVED, while the member list
	// of the peer checks, a step behind, still approves it.
	if err := r.core.RemoveNode(r.asker.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := peerClient(t, r.asker, r.leaderAddr).Leave(transport.WithPeer(t.Context(), r.leader.ID), &pb.LeaveRequest{}); err != nil {
		t.Fatalf("Leave of a node the leader's store records as REMOVED = %v, want OK", err)
	}
	if n, ok, err := records.Node(r.core.Store(), r.asker.ID); err != nil || !ok || n.GetState() != pb.NodeState_NODE_STATE_REMOVED {
		t.Fatalf("the leader records the node that left as %v (%v, %v), want REMOVED", n.GetState(), ok, err)
	}
}

// A refusal of the node as removed ends Leave at once: the node is removed
// already.
func TestLeaveOfARemovedNodeIsRefusedAsRemoved(t *testing.T) {
	r := newRenewing(t)
	r.nodes.Remove(r.asker)
	follower := r.follower(t, r.leader.ID, r.leaderAddr, true)
	var called calls
	err := join.Leave(t.Context(), r.asker.ID, false, []membership.PeerAddr{{ID: r.leader.ID, Addr: r.leaderAddr}, follower}, called.client(t, r.asker))
	if !errors.Is(err, transport.ErrRemoved) {
		t.Fatalf("Leave = %v, want transport.ErrRemoved", err)
	}
	if want := []string{r.leaderAddr}; !reflect.DeepEqual(called.called(), want) {
		t.Errorf("Leave called %v, want %v alone", called.called(), want)
	}
}

// refusingLeader is a leader that refuses each Leave without force, and each
// MoveClusterFoldersOff, as the caller's containers with Cluster folders didn't
// move, and removes the caller with force.
type refusingLeader struct {
	pbconnect.UnimplementedPeerServiceHandler
}

func (refusingLeader) MoveClusterFoldersOff(context.Context, *pb.MoveClusterFoldersOffRequest) (*pb.MoveClusterFoldersOffResponse, error) {
	return nil, (&join.NotMovedError{Words: "web didn't move"}).ConnectError()
}

func (refusingLeader) Leave(_ context.Context, req *pb.LeaveRequest) (*pb.LeaveResponse, error) {
	if req.GetForce() {
		return &pb.LeaveResponse{}, nil
	}
	return nil, (&join.NotMovedError{Words: "web didn't move"}).ConnectError()
}

// The leader's refusal of a Leave, or a MoveClusterFoldersOff, whose planned
// moves didn't complete ends the call at once, with its few words: no other
// peer is asked. With force, Leave asks the leader to remove the node anyway.
func TestLeaveEndsOnTheLeadersRefusalToMoveFirst(t *testing.T) {
	rpc := connect.NewServer()
	pbconnect.RegisterPeerServiceHandler(rpc, refusingLeader{})
	var asked []string
	client := func(addr string) pbconnect.PeerServiceClient {
		asked = append(asked, addr)
		return pbconnect.NewPeerServiceClient(connect.NewClient(connectinprocess.New(rpc)))
	}
	peers := []membership.PeerAddr{{ID: uuid.New(), Addr: "hub1.local:7443"}, {ID: uuid.New(), Addr: "nuc-office.local:7443"}}
	err := join.Leave(t.Context(), uuid.New(), false, peers, client)
	if !errors.Is(err, join.ErrNotMoved) || !strings.HasSuffix(err.Error(), "not removed: web didn't move") {
		t.Fatalf("Leave = %v, want join.ErrNotMoved, ending %q", err, "not removed: web didn't move")
	}
	if want := []string{"hub1.local:7443"}; !reflect.DeepEqual(asked, want) {
		t.Errorf("Leave asked %v, want %v alone", asked, want)
	}
	if err := join.Leave(t.Context(), uuid.New(), true, peers, client); err != nil {
		t.Errorf("Leave with force = %v, want the leader to remove the node", err)
	}
	asked = nil
	err = join.MoveClusterFoldersOff(t.Context(), peers, client)
	if nm, ok := errors.AsType[*join.NotMovedError](err); !ok || nm.Words != "web didn't move" {
		t.Fatalf("MoveClusterFoldersOff = %v, want a join.NotMovedError saying %q", err, "web didn't move")
	}
	if want := []string{"hub1.local:7443"}; !reflect.DeepEqual(asked, want) {
		t.Errorf("MoveClusterFoldersOff asked %v, want %v alone", asked, want)
	}
}

// failingLeader is a leader whose every MoveClusterFoldersOff fails, as on a
// store it can't read.
type failingLeader struct {
	pbconnect.UnimplementedPeerServiceHandler
}

func (failingLeader) MoveClusterFoldersOff(context.Context, *pb.MoveClusterFoldersOffRequest) (*pb.MoveClusterFoldersOffResponse, error) {
	return nil, connect.NewError(connect.CodeInternal, "join: MoveClusterFoldersOff: the store can't be read")
}

// The leader's refusal of a MoveClusterFoldersOff of another kind is no failure
// to reach a leader: the error carries it as a RefusedError, with its own
// code and words. A member that doesn't lead, and knows of no leader,
// refuses as no leader would.
func TestMoveClusterFoldersOffCarriesTheLeadersRefusal(t *testing.T) {
	rpc := connect.NewServer()
	pbconnect.RegisterPeerServiceHandler(rpc, failingLeader{})
	client := func(string) pbconnect.PeerServiceClient {
		return pbconnect.NewPeerServiceClient(connect.NewClient(connectinprocess.New(rpc)))
	}
	err := join.MoveClusterFoldersOff(t.Context(), []membership.PeerAddr{{ID: uuid.New(), Addr: "hub1.local:7443"}}, client)
	if r, ok := errors.AsType[*join.RefusedError](err); !ok || r.Err.Code() != connect.CodeInternal || r.Err.Message() != "join: MoveClusterFoldersOff: the store can't be read" {
		t.Fatalf("MoveClusterFoldersOff = %v, want a join.RefusedError carrying the leader's Internal answer", err)
	}

	r := newRenewing(t)
	follower := r.follower(t, uuid.Nil, "", false)
	var called calls
	err = join.MoveClusterFoldersOff(t.Context(), []membership.PeerAddr{follower}, called.client(t, r.asker))
	if _, ok := errors.AsType[*join.RefusedError](err); err == nil || ok {
		t.Fatalf("MoveClusterFoldersOff with no leader known = %v, want an error that is no join.RefusedError", err)
	}
}

// A member that does not lead refuses MoveClusterFoldersOff, naming the leader,
// and MoveClusterFoldersOff asks the leader next, which moves what the calling
// node owns, here nothing, and answers.
func TestMoveClusterFoldersOffAsksTheLeader(t *testing.T) {
	r := newRenewing(t)
	follower := r.follower(t, r.leader.ID, r.leaderAddr, true)
	var called calls
	if err := join.MoveClusterFoldersOff(t.Context(), []membership.PeerAddr{follower}, called.client(t, r.asker)); err != nil {
		t.Fatal(err)
	}
	if want := []string{follower.Addr, r.leaderAddr}; !reflect.DeepEqual(called.called(), want) {
		t.Errorf("MoveClusterFoldersOff called %v, want %v", called.called(), want)
	}
	if n, ok, err := records.Node(r.core.Store(), r.asker.ID); err != nil || !ok || n.GetState() != pb.NodeState_NODE_STATE_APPROVED {
		t.Errorf("the leader records the node as %v (%v, %v) after MoveClusterFoldersOff, want APPROVED still", n.GetState(), ok, err)
	}
}
