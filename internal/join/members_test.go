package join_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/szatmary/homestead/examples"
	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodetest"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/replication"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/servicesctl/servicestest"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// listing is a leader serving Members as its port does, and a worker that
// asks for the list.
type listing struct {
	core       *daemon.Core
	services   *servicestest.Supervisor
	server     *nodetest.Node
	serverAddr string
	worker     *nodetest.Node
}

// newListing returns a listing whose worker the leader's store records in
// state.
func newListing(t *testing.T, state pb.NodeState) *listing {
	t.Helper()
	services := servicestest.New()
	core, _ := newLeaderWith(t, slog.DiscardHandler, services)
	nodes := nodetest.New(t)
	l := &listing{core: core, services: services, server: nodes.AddNode(t), worker: nodes.AddNode(t)}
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
		if m.State != pb.NodeState_NODE_STATE_APPROVED || len(m.CertPublicKey) == 0 {
			t.Errorf("the list applied holds %+v, want an APPROVED member with its key", m)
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

// writeWorkload has core write the workload name, defined by the
// example hello file.
func writeWorkload(t *testing.T, core *daemon.Core, name string) {
	t.Helper()
	writeWorkloadFile(t, core, name, examples.Hello())
}

// writeWorkloadFile has core write the workload name, defined by file.
func writeWorkloadFile(t *testing.T, core *daemon.Core, name string, file []byte) {
	t.Helper()
	value, err := proto.Marshal(&pb.WorkloadRecord{Kind: "container", File: file, Created: timestamppb.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(records.WorkloadKey(name), value); err != nil {
		t.Fatal(err)
	}
}

// workloadIDs returns the IDs of the workload records of msg, in order.
func workloadIDs(msg *pb.MembersResponse) []string {
	var ids []string
	for _, r := range msg.GetWorkloads() {
		ids = append(ids, r.GetId())
	}
	return ids
}

// Members sends the live workload records with the member list, with their
// stamps and in key order, and a worker that follows it gets them as the
// store holds them.
func TestMembersSendsWorkloads(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	writeWorkload(t, l.core, "web")
	writeWorkload(t, l.core, "hello")
	writeWorkload(t, l.core, "gone")
	if err := l.core.Delete(records.WorkloadKey("gone")); err != nil {
		t.Fatal(err)
	}
	msg, err := l.members(t, t.Context()).Receive()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := workloadIDs(msg), []string{"hello", "web"}; !slices.Equal(got, want) {
		t.Fatalf("the list carries the workloads %v, want the live ones, %v", got, want)
	}
	list, err := join.MembersOf(t.Context(), l.worker.ID, l.server.ID, peerClient(t, l.worker, l.serverAddr))
	if err != nil {
		t.Fatal(err)
	}
	want, err := l.core.Store().List(store.KindWorkload)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(list.Workloads, want) {
		t.Fatalf("MemberList.Workloads = %+v, want the leader's records, with their stamps, %+v", list.Workloads, want)
	}
}

// Members sends the list again after a workload is written and after one is
// deleted, which shows as the record's absence.
func TestMembersResendsOnWorkloadChange(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	stream := l.members(t, t.Context())
	receive := func() []string {
		msg, err := stream.Receive()
		if err != nil {
			t.Fatal(err)
		}
		return workloadIDs(msg)
	}
	if got := receive(); len(got) != 0 {
		t.Fatalf("the first list carries the workloads %v, want none", got)
	}
	writeWorkload(t, l.core, "hello")
	if got := receive(); !slices.Equal(got, []string{"hello"}) {
		t.Fatalf("the list after a write carries the workloads %v, want [hello]", got)
	}
	if err := l.core.Delete(records.WorkloadKey("hello")); err != nil {
		t.Fatal(err)
	}
	if got := receive(); len(got) != 0 {
		t.Fatalf("the list after a deletion carries the workloads %v, want none", got)
	}
}

// withWorkloads serves the leader's member list with workloads and
// assignments added to it, as sent.
type withWorkloads struct {
	pbconnect.UnimplementedPeerServiceHandler
	core         *daemon.Core
	workloads    []*pb.Record
	assignments  []*pb.Record
	erase        []*pb.Record
	shares       []*pb.Record
	secretValues []*pb.SecretValue
}

func (w withWorkloads) Members(_ context.Context, _ *pb.MembersRequest, stream pbconnect.PeerServiceMembersServerStream) error {
	nodes, err := w.core.Store().List(store.KindNode)
	if err != nil {
		return connect.NewError(connect.CodeInternal, err.Error())
	}
	msg := &pb.MembersResponse{Workloads: w.workloads, Assignments: w.assignments, Erase: w.erase, Shares: w.shares, SecretValues: w.secretValues}
	for _, r := range nodes {
		msg.Members = append(msg.Members, replication.ToProto(r))
	}
	return stream.Send(msg)
}

// FollowMembers ends with an error at a list that names a workload twice,
// and the error names it.
func TestCheckListRefusesWorkloadNamedTwice(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	writeWorkload(t, l.core, "hello")
	good, ok, err := l.core.Store().Lookup(records.WorkloadKey("hello"))
	if err != nil || !ok {
		t.Fatalf("the leader's workload: %v, %v", ok, err)
	}
	rec := replication.ToProto(good)
	addr := servePeer(t, l.server, withWorkloads{core: l.core, workloads: []*pb.Record{rec, rec}})
	err = join.FollowMembers(t.Context(), l.worker.ID, l.server.ID, peerClient(t, l.worker, addr), func(join.MemberList) error {
		t.Error("FollowMembers applied a list that names a workload twice")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "hello") {
		t.Fatalf("FollowMembers = %v, want an error naming the workload hello", err)
	}
}

// FollowMembers ends with an error at a list that carries a workload record
// that records.Check refuses, a deletion marker, or a record of another kind.
func TestCheckListRefusesBadWorkload(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	writeWorkload(t, l.core, "hello")
	good, ok, err := l.core.Store().Lookup(records.WorkloadKey("hello"))
	if err != nil || !ok {
		t.Fatalf("the leader's workload: %v, %v", ok, err)
	}
	node, ok, err := l.core.Store().Lookup(nodeKey(l.worker.ID))
	if err != nil || !ok {
		t.Fatalf("the leader's record of the worker: %v, %v", ok, err)
	}
	notAWorkload := good
	notAWorkload.Value = []byte("not a workload record")
	deleted := store.Record{Key: records.WorkloadKey("hello"), Stamp: good.Stamp, Deleted: true}
	for name, tc := range map[string]struct {
		rec  store.Record
		want string
	}{
		"a value that is no workload record": {notAWorkload, "workload record"},
		"a deletion marker":                  {deleted, "not a live workload record"},
		"a node record":                      {node, "not a live workload record"},
	} {
		t.Run(name, func(t *testing.T) {
			addr := servePeer(t, l.server, withWorkloads{core: l.core, workloads: []*pb.Record{replication.ToProto(tc.rec)}})
			err := join.FollowMembers(t.Context(), l.worker.ID, l.server.ID, peerClient(t, l.worker, addr), func(join.MemberList) error {
				t.Error("FollowMembers applied a list with a bad workload record")
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("FollowMembers = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

// writeAssignment has core write the assignment of the container name to
// nodes.
func writeAssignment(t *testing.T, core *daemon.Core, name string, nodes ...uuid.UUID) {
	t.Helper()
	a := &pb.AssignmentRecord{}
	for _, n := range nodes {
		a.Nodes = append(a.Nodes, n.String())
	}
	r, err := records.AssignmentRecord(name, a)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(r.Key, r.Value); err != nil {
		t.Fatal(err)
	}
}

// The member list carries the live assignment records beside the workloads,
// with their stamps, and wakes a Members stream when one changes.
func TestMemberListCarriesAssignments(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	writeWorkload(t, l.core, "web")
	writeWorkload(t, l.core, "hello")
	writeAssignment(t, l.core, "web", l.worker.ID)
	writeAssignment(t, l.core, "hello", l.worker.ID, l.server.ID)
	writeAssignment(t, l.core, "gone", l.worker.ID)
	if err := l.core.Delete(store.Key{Kind: store.KindAssignment, ID: "gone"}); err != nil {
		t.Fatal(err)
	}
	list, err := join.MembersOf(t.Context(), l.worker.ID, l.server.ID, peerClient(t, l.worker, l.serverAddr))
	if err != nil {
		t.Fatal(err)
	}
	want, err := l.core.Store().List(store.KindAssignment)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) != 2 || !reflect.DeepEqual(list.Assignments, want) {
		t.Fatalf("MemberList.Assignments = %+v, want the two live records, with their stamps, %+v", list.Assignments, want)
	}

	stream := l.members(t, t.Context())
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}
	writeAssignment(t, l.core, "web", l.server.ID)
	msg, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if got := msg.GetAssignments(); len(got) != 2 {
		t.Fatalf("the list after a write carries %d assignments, want 2", len(got))
	}
}

// FollowMembers ends with an error naming the record at a list whose
// assignments hold one that is not live, one of another kind, or one listed
// twice.
func TestCheckListRefusesBadAssignment(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	writeWorkload(t, l.core, "hello")
	writeAssignment(t, l.core, "hello", l.worker.ID)
	good, ok, err := l.core.Store().Lookup(store.Key{Kind: store.KindAssignment, ID: "hello"})
	if err != nil || !ok {
		t.Fatalf("the leader's assignment: %v, %v", ok, err)
	}
	workload, ok, err := l.core.Store().Lookup(records.WorkloadKey("hello"))
	if err != nil || !ok {
		t.Fatalf("the leader's workload: %v, %v", ok, err)
	}
	deleted := store.Record{Key: good.Key, Stamp: good.Stamp, Deleted: true}
	for name, tc := range map[string]struct {
		recs []store.Record
		want string
	}{
		"a deletion marker":   {[]store.Record{deleted}, "not a live assignment record"},
		"a workload record":   {[]store.Record{workload}, "not a live assignment record"},
		"a name listed twice": {[]store.Record{good, good}, "assignment record hello twice"},
	} {
		t.Run(name, func(t *testing.T) {
			var sent []*pb.Record
			for _, r := range tc.recs {
				sent = append(sent, replication.ToProto(r))
			}
			addr := servePeer(t, l.server, withWorkloads{core: l.core, assignments: sent})
			err := join.FollowMembers(t.Context(), l.worker.ID, l.server.ID, peerClient(t, l.worker, addr), func(join.MemberList) error {
				t.Error("FollowMembers applied a list with a bad assignment record")
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "hello") {
				t.Fatalf("FollowMembers = %v, want an error naming hello and containing %q", err, tc.want)
			}
		})
	}
}

// writeErase has core write the erase record of the container name created
// at start.
func writeErase(t *testing.T, core *daemon.Core, name string) {
	t.Helper()
	value, err := records.EraseValue(start)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(records.EraseKey(name, start), value); err != nil {
		t.Fatal(err)
	}
}

// The member list carries the live erase records, with their stamps, and
// wakes a Members stream when one changes; a malformed one fails the list as
// a malformed workload does.
func TestMemberListCarriesErase(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	writeErase(t, l.core, "db")
	writeErase(t, l.core, "old")
	if err := l.core.Delete(records.EraseKey("old", start)); err != nil {
		t.Fatal(err)
	}
	list, err := join.MembersOf(t.Context(), l.worker.ID, l.server.ID, peerClient(t, l.worker, l.serverAddr))
	if err != nil {
		t.Fatal(err)
	}
	want, err := l.core.Store().List(store.KindErase)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) != 1 || !reflect.DeepEqual(list.Erase, want) {
		t.Fatalf("MemberList.Erase = %+v, want the one live record, with its stamp, %+v", list.Erase, want)
	}

	stream := l.members(t, t.Context())
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}
	writeErase(t, l.core, "web")
	msg, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if got := msg.GetErase(); len(got) != 2 {
		t.Fatalf("the list after a write carries %d erase records, want 2", len(got))
	}

	bad := replication.ToProto(want[0])
	bad.Value = []byte{0xff, 0xff, 0xff}
	addr := servePeer(t, l.server, withWorkloads{core: l.core, erase: []*pb.Record{bad}})
	err = join.FollowMembers(t.Context(), l.worker.ID, l.server.ID, peerClient(t, l.worker, addr), func(join.MemberList) error {
		t.Error("FollowMembers applied a list with a malformed erase record")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), want[0].Key.ID) {
		t.Fatalf("FollowMembers = %v, want an error naming the record %s", err, want[0].Key.ID)
	}
}

const mediaID = "7d0c35f4-1b1e-4a8e-9a43-6f6f3c1d2b5a"

// writeShare has core write share Media, of ID id, the folder /srv/media on
// core's own node.
func writeShare(t *testing.T, core *daemon.Core, id string) {
	t.Helper()
	value, err := records.ShareValue(records.Share{ID: id, ShareRecord: &pb.ShareRecord{Name: "Media", NodeId: core.ID().String(), Path: "/srv/media"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(records.ShareKey(id), value); err != nil {
		t.Fatal(err)
	}
}

// The member list carries the live share records, with their stamps, and
// wakes a Members stream when one changes; a malformed one fails the list as
// a malformed workload does.
func TestMemberListCarriesShares(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	stream := l.members(t, t.Context())
	if msg, err := stream.Receive(); err != nil || len(msg.GetShares()) != 0 {
		t.Fatalf("the first list: %v, %v; want no shares", msg.GetShares(), err)
	}
	writeShare(t, l.core, mediaID)
	if msg, err := stream.Receive(); err != nil || len(msg.GetShares()) != 1 {
		t.Fatalf("the list after a share's write: %v, %v; want the share", msg.GetShares(), err)
	}
	list, err := join.MembersOf(t.Context(), l.worker.ID, l.server.ID, peerClient(t, l.worker, l.serverAddr))
	if err != nil {
		t.Fatal(err)
	}
	want, err := l.core.Store().List(store.KindShare)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) != 1 || !reflect.DeepEqual(list.Shares, want) {
		t.Fatalf("MemberList.Shares = %+v, want the one live record, with its stamp, %+v", list.Shares, want)
	}

	bad := replication.ToProto(want[0])
	bad.Value = []byte{0xff, 0xff, 0xff}
	addr := servePeer(t, l.server, withWorkloads{core: l.core, shares: []*pb.Record{bad}})
	err = join.FollowMembers(t.Context(), l.worker.ID, l.server.ID, peerClient(t, l.worker, addr), func(join.MemberList) error {
		t.Error("FollowMembers applied a list with a malformed share record")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), mediaID) {
		t.Fatalf("FollowMembers = %v, want an error naming the record %s", err, mediaID)
	}
}

// serveKV has the leader's services serve the KV, their copy of its folder
// in charge, and returns it.
func (l *listing) serveKV(t *testing.T) *servicestest.KV {
	t.Helper()
	kv := l.services.ServeKV(t)
	r, err := records.NextSynced(records.KVName, records.Synced{}, false, l.core.ID(), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.core.Write(r.Key, r.Value); err != nil {
		t.Fatal(err)
	}
	return kv
}

// putValue puts value, sealed under dk as the value of the secret name, in
// kv's file of a new value ID, and returns the record that names it.
func putValue(t *testing.T, kv *servicestest.KV, dk secrets.DataKey, name, value string) (store.Key, []byte) {
	t.Helper()
	valueID := records.NewValueID()
	sealed, err := secrets.SealValue(dk, name, valueID, []byte(value))
	if err != nil {
		t.Fatal(err)
	}
	kv.Add(valueID, sealed)
	k, rec, err := secrets.ValueRecord(dk, name, valueID)
	if err != nil {
		t.Fatal(err)
	}
	return k, rec
}

// writeSecret has the leader set value as the secret name, as the API does:
// sealed under the cluster's data key in kv, and the record that names it
// written.
func (l *listing) writeSecret(t *testing.T, kv *servicestest.KV, name, value string) {
	t.Helper()
	var dk secrets.DataKey
	err := l.core.WithStore(func(s *store.Store, kr *secrets.Keyring) error {
		var err error
		dk, err = kr.Current(s)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	k, rec := putValue(t, kv, dk, name, value)
	if err := l.core.Write(k, rec); err != nil {
		t.Fatal(err)
	}
}

// usingSecret is the file of a container that has the secret name as the
// environment variable target.
func usingSecret(name, target string) []byte {
	return []byte("[Container]\nImage=docker.io/library/busybox:1.37\nSecret=" + name + ",type=env,target=" + target + "\n")
}

// secretValueID is the value ID that the record of the secret name in
// core's store holds.
func secretValueID(t *testing.T, core *daemon.Core, name string) string {
	t.Helper()
	r, ok, err := core.Store().Get(records.SecretKey(name))
	if err != nil || !ok {
		t.Fatalf("the record of secret %s: %v, %v", name, ok, err)
	}
	rec, err := records.CheckedSecret(r)
	if err != nil {
		t.Fatal(err)
	}
	return rec.GetValueId()
}

// sentValues returns the secret values msg carries, in order, each as
// NAME=VALUE@VALUEID.
func sentValues(msg *pb.MembersResponse) []string {
	var out []string
	for _, v := range msg.GetSecretValues() {
		out = append(out, v.GetName()+"="+string(v.GetValue())+"@"+v.GetValueId())
	}
	return out
}

// The member list carries the values of the secrets that the containers
// assigned to the caller name, as the KV holds them, each with its record's
// value ID, and of no other secret: not those of another node's containers,
// nor one that no container names, nor the cluster's own, which the store
// holds too. A new value sends the list again, with it, and a worker that
// follows the list gets the values by name.
func TestMemberListCarriesTheCallersSecretValues(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	kv := l.serveKV(t)
	l.writeSecret(t, kv, "mediaserver/CLAIM_TOKEN", "claim-4471")
	l.writeSecret(t, kv, "immich-server/DB_PASSWORD", "db-9902")
	l.writeSecret(t, kv, "unused", "nobody-1234")
	writeWorkloadFile(t, l.core, "mediaserver", usingSecret("mediaserver/CLAIM_TOKEN", "CLAIM_TOKEN"))
	writeWorkloadFile(t, l.core, "immich-server", usingSecret("immich-server/DB_PASSWORD", "DB_PASSWORD"))
	writeAssignment(t, l.core, "mediaserver", l.worker.ID)
	writeAssignment(t, l.core, "immich-server", l.server.ID)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	stream := l.members(t, ctx)
	msg, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	first := secretValueID(t, l.core, "mediaserver/CLAIM_TOKEN")
	if got, want := sentValues(msg), []string{"mediaserver/CLAIM_TOKEN=claim-4471@" + first}; !slices.Equal(got, want) {
		t.Fatalf("the list carries the values %q, want %q", got, want)
	}

	l.writeSecret(t, kv, "mediaserver/CLAIM_TOKEN", "claim-5582")
	if msg, err = stream.Receive(); err != nil {
		t.Fatal(err)
	}
	second := secretValueID(t, l.core, "mediaserver/CLAIM_TOKEN")
	if got, want := sentValues(msg), []string{"mediaserver/CLAIM_TOKEN=claim-5582@" + second}; second == first || !slices.Equal(got, want) {
		t.Fatalf("the list after a new value carries %q, want %q, under a new value ID", got, want)
	}

	list, err := join.MembersOf(t.Context(), l.worker.ID, l.server.ID, peerClient(t, l.worker, l.serverAddr))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]join.SecretValue{"mediaserver/CLAIM_TOKEN": {Value: []byte("claim-5582"), ValueID: second}}
	if !reflect.DeepEqual(list.SecretValues, want) {
		t.Fatalf("MemberList.SecretValues = %v, want %v", list.SecretValues, want)
	}
}

// A secret that a container of the caller names, and whose record this node
// does not hold, is left out of the list: the container waits for it on the
// caller, and the record's arrival sends the list again, with its value.
func TestMembersSendsAValueOnceItsRecordComes(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	kv := l.serveKV(t)
	writeWorkloadFile(t, l.core, "mediaserver", usingSecret("mediaserver/CLAIM_TOKEN", "CLAIM_TOKEN"))
	writeAssignment(t, l.core, "mediaserver", l.worker.ID)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	stream := l.members(t, ctx)
	if msg, err := stream.Receive(); err != nil || len(msg.GetSecretValues()) != 0 {
		t.Fatalf("the list before the secret's record: %q, %v; want no value", sentValues(msg), err)
	}
	l.writeSecret(t, kv, "mediaserver/CLAIM_TOKEN", "claim-4471")
	msg, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := sentValues(msg), []string{"mediaserver/CLAIM_TOKEN=claim-4471@" + secretValueID(t, l.core, "mediaserver/CLAIM_TOKEN")}; !slices.Equal(got, want) {
		t.Fatalf("the list once the record came carries %q, want %q", got, want)
	}
}

// A secret whose record names a value the KV doesn't hold is left out of
// the list, as one with no record is: the value is lost, and the container
// waits until it is set again.
func TestMembersLeavesOutALostValue(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	kv := l.serveKV(t)
	l.writeSecret(t, kv, "app1/DB_PASSWORD", "db-9902")
	kv.Remove(secretValueID(t, l.core, "app1/DB_PASSWORD"))
	writeWorkloadFile(t, l.core, "app1", usingSecret("app1/DB_PASSWORD", "DB_PASSWORD"))
	writeAssignment(t, l.core, "app1", l.worker.ID)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if msg, err := l.members(t, ctx).Receive(); err != nil || len(msg.GetSecretValues()) != 0 {
		t.Fatalf("the list with the value lost: %q, %v; want no value", sentValues(msg), err)
	}
}

// A value this node can't open, as one sealed under a data key it does not
// hold, ends the list with Unavailable, naming the secret: the worker follows
// the list again later, or from another node.
func TestMembersEndsAtAValueItCannotOpen(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	k, rec := putValue(t, l.serveKV(t), secrets.NewDataKey(), "mediaserver/CLAIM_TOKEN", "claim-4471")
	if err := l.core.Write(k, rec); err != nil {
		t.Fatal(err)
	}
	writeWorkloadFile(t, l.core, "mediaserver", usingSecret("mediaserver/CLAIM_TOKEN", "CLAIM_TOKEN"))
	writeAssignment(t, l.core, "mediaserver", l.worker.ID)
	_, err := l.members(t, t.Context()).Receive()
	wantCode(t, err, connect.CodeUnavailable, "mediaserver/CLAIM_TOKEN")
}

// FollowMembers ends with an error at a list that carries a secret value it
// may not hold: one of the cluster's own, one whose name breaks the rule,
// one empty or too large, one with no value ID, or one named twice. The
// error names the secret, and never holds the value.
func TestCheckListRefusesBadSecretValues(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	const value = "claim-4471"
	good := func(name string) *pb.SecretValue {
		return &pb.SecretValue{Name: name, Value: []byte(value), ValueId: records.NewValueID()}
	}
	empty, large, noID, badID := good("mediaserver/CLAIM_TOKEN"), good("mediaserver/CLAIM_TOKEN"), good("mediaserver/CLAIM_TOKEN"), good("mediaserver/CLAIM_TOKEN")
	empty.Value = nil
	large.Value = []byte(strings.Repeat(value, records.MaxSecretBytes/len(value)+1))
	noID.ValueId = ""
	badID.ValueId = "1765900000000.0." + l.server.ID.String()
	for name, tc := range map[string]struct {
		sent   []*pb.SecretValue
		secret string
	}{
		"the cluster's own":     {[]*pb.SecretValue{good("system/ca-key")}, "system/ca-key"},
		"a name the rule bars":  {[]*pb.SecretValue{good("mediaserver//CLAIM_TOKEN")}, "mediaserver//CLAIM_TOKEN"},
		"an empty value":        {[]*pb.SecretValue{empty}, "mediaserver/CLAIM_TOKEN"},
		"a value too large":     {[]*pb.SecretValue{large}, "mediaserver/CLAIM_TOKEN"},
		"no value ID":           {[]*pb.SecretValue{noID}, "mediaserver/CLAIM_TOKEN"},
		"a malformed value ID":  {[]*pb.SecretValue{badID}, "mediaserver/CLAIM_TOKEN"},
		"a secret listed twice": {[]*pb.SecretValue{good("mediaserver/CLAIM_TOKEN"), good("mediaserver/CLAIM_TOKEN")}, "mediaserver/CLAIM_TOKEN"},
	} {
		t.Run(name, func(t *testing.T) {
			addr := servePeer(t, l.server, withWorkloads{core: l.core, secretValues: tc.sent})
			err := join.FollowMembers(t.Context(), l.worker.ID, l.server.ID, peerClient(t, l.worker, addr), func(join.MemberList) error {
				t.Error("FollowMembers applied a list with a bad secret value")
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), tc.secret) || strings.Contains(err.Error(), value) {
				t.Fatalf("FollowMembers = %v, want an error naming %s, without its value", err, tc.secret)
			}
		})
	}
}

// A secret value printed with fmt, whatever the verb, or logged with
// log/slog, shows its value ID alone, never its value.
func TestSecretValueNeverPrintsItsValue(t *testing.T) {
	v := join.SecretValue{Value: []byte("claim-4471"), ValueID: "fedcba9876543210fedcba9876543210"}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		if got := fmt.Sprintf(verb, v); strings.Contains(got, "claim") || strings.Contains(got, fmt.Sprintf("%x", "claim")) {
			t.Errorf("fmt %s shows %q, which holds the value", verb, got)
		}
	}
	if got := fmt.Sprintf("%v", map[string]join.SecretValue{"mediaserver/CLAIM_TOKEN": v}); strings.Contains(got, "claim-4471") {
		t.Errorf("a map of values prints as %q, which holds the value", got)
	}
	var logged strings.Builder
	slog.New(slog.NewTextHandler(&logged, nil)).Info("a value", "value", v)
	if got := logged.String(); strings.Contains(got, "claim") || !strings.Contains(got, v.ValueID) {
		t.Errorf("slog shows %q; want the value ID alone", got)
	}
}
