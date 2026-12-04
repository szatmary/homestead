package join_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodetest"
	"github.com/szatmary/homestead/internal/replication"
	"github.com/szatmary/homestead/internal/transport"
)

// listing is a leader serving Members as its port does, and a worker that
// asks for the list.
type listing struct {
	core       *daemon.Core
	server     *nodetest.Node
	serverAddr string
	worker     *nodetest.Node
}

// newListing returns a listing whose worker the leader's store records in
// state.
func newListing(t *testing.T, state pb.NodeState) *listing {
	t.Helper()
	core, _ := newLeader(t)
	nodes := nodetest.New(t)
	l := &listing{core: core, server: nodes.AddNode(t), worker: nodes.AddNode(t)}
	l.serverAddr = servePeer(t, l.server, peers{joins: core.Joins()})
	recordNode(t, core, l.worker.ID, state, pb.Priority_PRIORITY_NEVER)
	return l
}

func (l *listing) members(t *testing.T, ctx context.Context) pbconnect.PeerServiceMembersClientStream {
	t.Helper()
	stream, err := peerClient(t, l.worker, l.serverAddr).Members(transport.WithPeer(ctx, l.server.ID), &pb.MembersRequest{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := stream.Close(); err != nil {
			t.Errorf("close the Members stream: %v", err)
		}
	})
	return stream
}

// next returns the IDs and states of the next list on stream.
func next(t *testing.T, stream pbconnect.PeerServiceMembersClientStream) map[string]pb.NodeState {
	t.Helper()
	msg, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]pb.NodeState{}
	for _, r := range msg.GetMembers() {
		n := &pb.NodeRecord{}
		if err := proto.Unmarshal(r.GetValue(), n); err != nil {
			t.Fatal(err)
		}
		states[r.GetId()] = n.GetState()
	}
	return states
}

// Members sends the list when the call begins, and again after each change
// to a node record: every APPROVED and REMOVED node, the caller among them.
func TestMembersSendsTheListAgainAfterEachNodeRecordChange(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	stream := l.members(t, t.Context())
	want := map[string]pb.NodeState{
		l.core.ID().String(): pb.NodeState_NODE_STATE_APPROVED,
		l.worker.ID.String(): pb.NodeState_NODE_STATE_APPROVED,
	}
	if got := next(t, stream); !mapsEqual(got, want) {
		t.Fatalf("the first list holds %v, want %v", got, want)
	}

	removed := recordNode(t, l.core, uuid.New(), pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL)
	want[removed.ID.String()] = pb.NodeState_NODE_STATE_REMOVED
	if got := next(t, stream); !mapsEqual(got, want) {
		t.Fatalf("the list after a removal holds %v, want %v", got, want)
	}

	// A PENDING node is no member, but its record is a node record.
	recordNode(t, l.core, uuid.New(), pb.NodeState_NODE_STATE_PENDING, pb.Priority_PRIORITY_NORMAL)
	if got := next(t, stream); !mapsEqual(got, want) {
		t.Fatalf("the list after a PENDING record holds %v, want %v", got, want)
	}
}

func mapsEqual(a, b map[string]pb.NodeState) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// Members is served only to an approved member: a node the leader's store
// does not record as APPROVED is refused, though it passes the peer checks
// of the connection.
func TestMembersIsRefusedToANodeThatIsNotAnApprovedMember(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_PENDING)
	_, err := l.members(t, t.Context()).Receive()
	wantCode(t, err, connect.CodePermissionDenied, "not an approved member")
}

// FollowMembers applies each list, as members.json holds it and as the
// store records it came from, with their stamps, until its context ends, and
// then returns nil.
func TestFollowMembersAppliesEachList(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	ctx, cancel := context.WithCancel(t.Context())
	lists := make(chan join.MemberList)
	done := make(chan error, 1)
	go func() {
		done <- join.FollowMembers(ctx, l.worker.ID, l.server.ID, peerClient(t, l.worker, l.serverAddr), func(m join.MemberList) error {
			lists <- m
			return nil
		})
	}()
	first := <-lists
	if len(first.Members) != 2 || !slices.IsSortedFunc(first.Members, func(a, b nodefiles.Member) int { return strings.Compare(a.ID.String(), b.ID.String()) }) {
		t.Fatalf("the first list applied is %+v, want the two members in order of UUID", first.Members)
	}
	for _, m := range first.Members {
		if m.State != pb.NodeState_NODE_STATE_APPROVED || m.Addr != "" || len(m.CertPublicKey) == 0 {
			t.Errorf("the list applied holds %+v, want an APPROVED member with its key and no address", m)
		}
	}
	held, ok, err := l.core.Store().Lookup(nodeKey(l.worker.ID))
	if err != nil || !ok {
		t.Fatalf("the leader's record of the worker: %v, %v", ok, err)
	}
	if own, ok := first.Own(l.worker.ID); !ok || !reflect.DeepEqual(own, held) {
		t.Fatalf("the list's record of the worker is %+v, %v; want the leader's, with its stamp, %+v", own, ok, held)
	}
	added := recordNode(t, l.core, uuid.New(), pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_AVOID)
	second := <-lists
	if !slices.ContainsFunc(second.Members, func(m nodefiles.Member) bool { return m.ID == added.ID && m.Priority == pb.Priority_PRIORITY_AVOID }) {
		t.Fatalf("the second list applied is %+v, want the added member, at AVOID, in it", second.Members)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("FollowMembers = %v once its context ended, want nil", err)
	}
}

// FollowMembers ends with the error that applying a list returns, which it
// wraps.
func TestFollowMembersEndsWithTheErrorOfApplyingAList(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	refused := errors.New("refused by the test")
	err := join.FollowMembers(t.Context(), l.worker.ID, l.server.ID, peerClient(t, l.worker, l.serverAddr), func(join.MemberList) error { return refused })
	if !errors.Is(err, refused) {
		t.Fatalf("FollowMembers = %v, want the error the list's apply returned", err)
	}
}

// MembersOf returns the first list the Members stream sends.
func TestMembersOfReturnsTheList(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	list, err := join.MembersOf(t.Context(), l.worker.ID, l.server.ID, peerClient(t, l.worker, l.serverAddr))
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Members) != 2 || len(list.Records) != 2 {
		t.Fatalf("MembersOf = %+v, want the list of the leader and the worker", list)
	}
}

// FollowMembers ends with an error at a list that holds no APPROVED record of
// the node that follows it.
func TestFollowMembersRefusesAListWithoutTheFollower(t *testing.T) {
	core, _ := newLeader(t)
	nodes := nodetest.New(t)
	server, worker := nodes.AddNode(t), nodes.AddNode(t)
	addr := servePeer(t, server, withoutCaller{core: core})
	err := join.FollowMembers(t.Context(), worker.ID, server.ID, peerClient(t, worker, addr), func(join.MemberList) error {
		t.Error("FollowMembers applied a list that does not hold the follower")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "no APPROVED record of this node") {
		t.Fatalf("FollowMembers = %v, want an error saying the list does not hold the follower", err)
	}
}

// withoutCaller serves a member list that holds the leader's record alone.
type withoutCaller struct {
	pbconnect.UnimplementedPeerServiceHandler
	core *daemon.Core
}

func (w withoutCaller) Members(_ context.Context, _ *pb.MembersRequest, stream pbconnect.PeerServiceMembersServerStream) error {
	r, ok, err := w.core.Store().Lookup(nodeKey(w.core.ID()))
	if err != nil || !ok {
		return connect.NewError(connect.CodeInternal, fmt.Sprintf("the leader's own record: %v, %v", ok, err))
	}
	return stream.Send(&pb.MembersResponse{Members: []*pb.Record{replication.ToProto(r)}})
}
