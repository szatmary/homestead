package join_test

import (
	"context"
	"errors"
	"fmt"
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
	"github.com/szatmary/homestead/internal/store"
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

// workloadKey is the key of the workload record named name.
func workloadKey(name string) store.Key { return store.Key{Kind: store.KindWorkload, ID: name} }

// writeWorkload has core write the workload name, defined by the
// example hello file.
func writeWorkload(t *testing.T, core *daemon.Core, name string) {
	t.Helper()
	value, err := proto.Marshal(&pb.WorkloadRecord{Kind: "container", File: examples.Hello(), Created: timestamppb.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(workloadKey(name), value); err != nil {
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
	if err := l.core.Delete(workloadKey("gone")); err != nil {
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
	if err := l.core.Delete(workloadKey("hello")); err != nil {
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
	core        *daemon.Core
	workloads   []*pb.Record
	assignments []*pb.Record
	erase       []*pb.Record
	shares      []*pb.ShareLogin
}

func (w withWorkloads) Members(_ context.Context, _ *pb.MembersRequest, stream pbconnect.PeerServiceMembersServerStream) error {
	nodes, err := w.core.Store().List(store.KindNode)
	if err != nil {
		return connect.NewError(connect.CodeInternal, err.Error())
	}
	msg := &pb.MembersResponse{Workloads: w.workloads, Assignments: w.assignments, Erase: w.erase, Shares: w.shares}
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
	good, ok, err := l.core.Store().Lookup(workloadKey("hello"))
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
	good, ok, err := l.core.Store().Lookup(workloadKey("hello"))
	if err != nil || !ok {
		t.Fatalf("the leader's workload: %v, %v", ok, err)
	}
	node, ok, err := l.core.Store().Lookup(nodeKey(l.worker.ID))
	if err != nil || !ok {
		t.Fatalf("the leader's record of the worker: %v, %v", ok, err)
	}
	notAWorkload := good
	notAWorkload.Value = []byte("not a workload record")
	deleted := store.Record{Key: workloadKey("hello"), Stamp: good.Stamp, Deleted: true}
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
	workload, ok, err := l.core.Store().Lookup(workloadKey("hello"))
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

// writeShare has core write share Media, of ID id, with password pw sealed
// under the current data key.
func writeShare(t *testing.T, core *daemon.Core, id string) {
	t.Helper()
	dk, err := core.Keyring().Current(core.Store())
	if err != nil {
		t.Fatal(err)
	}
	writeShareUnder(t, core, id, dk)
}

// writeShareUnder has core write share Media, of ID id, with password pw
// sealed under dk.
func writeShareUnder(t *testing.T, core *daemon.Core, id string, dk secrets.DataKey) {
	t.Helper()
	sealed, err := secrets.SealSharePassword(dk, id, "pw")
	if err != nil {
		t.Fatal(err)
	}
	value, err := records.ShareValue(records.Share{ID: id, ShareRecord: &pb.ShareRecord{Name: "Media", Machine: "nas.example", Share: "media", User: "alice", Password: sealed, DataKeyId: dk.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(records.ShareKey(id), value); err != nil {
		t.Fatal(err)
	}
}

// writeRemoteWorkload has core write the container name, whose /media is
// the subfolder movies of the share of ID share, and assign it to node.
func writeRemoteWorkload(t *testing.T, core *daemon.Core, name, share string, node uuid.UUID) {
	t.Helper()
	file := "[Homestead]\nRemote=" + share + "/movies:/media\n\n[Container]\nImage=docker.io/library/busybox:1.37\n"
	value, err := records.WorkloadValue(name, []byte(file), start)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.Write(workloadKey(name), value); err != nil {
		t.Fatal(err)
	}
	writeAssignment(t, core, name, node)
}

// sharesOf returns the share logins of the member list the leader of l
// serves the worker now.
func (l *listing) sharesOf(t *testing.T) map[string]*pb.ShareLogin {
	t.Helper()
	list, err := join.MembersOf(t.Context(), l.worker.ID, l.server.ID, peerClient(t, l.worker, l.serverAddr))
	if err != nil {
		t.Fatal(err)
	}
	return list.Shares
}

// The member list carries how to log in to each share a container assigned
// to the caller uses, its password opened, and no other share's password,
// and is sent again when a share changes.
func TestMemberListCarriesShareLogins(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	stream := l.members(t, t.Context())
	if msg, err := stream.Receive(); err != nil || len(msg.GetShares()) != 0 {
		t.Fatalf("the first list: %v, %v; want no shares", msg.GetShares(), err)
	}
	writeShare(t, l.core, mediaID)
	if msg, err := stream.Receive(); err != nil || len(msg.GetShares()) != 0 {
		t.Fatalf("the list after a share's write: %v, %v; want no share, as no container of the caller uses it", msg.GetShares(), err)
	}
	const elsewhereID = "2b8f4d6a-9c1e-4a3b-8d5f-7e9a1c3b5d70"
	writeShare(t, l.core, elsewhereID)
	writeRemoteWorkload(t, l.core, "music", elsewhereID, l.core.ID())
	writeRemoteWorkload(t, l.core, "films", mediaID, l.worker.ID)
	want := &pb.ShareLogin{Id: mediaID, Name: "Media", Machine: "nas.example", Share: "media", User: "alice", Password: "pw"}
	if got := l.sharesOf(t); len(got) != 1 || !proto.Equal(got[mediaID], want) {
		t.Errorf("MemberList.Shares = %v, want %v alone", got, want)
	}
}

// The member list is sent again when a key wrap changes, with the passwords
// the new key opens: as a node just promoted gets its own wrap last.
func TestMemberListOpensSharesAsTheirKeyComes(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	later := secrets.NewDataKey()
	writeShareUnder(t, l.core, mediaID, later)
	writeRemoteWorkload(t, l.core, "films", mediaID, l.worker.ID)
	// A list that never comes fails the test, not hangs it.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	stream := l.members(t, ctx)
	if msg, err := stream.Receive(); err != nil || len(msg.GetShares()) != 0 {
		t.Fatalf("the first list: %v, %v; want no share, as its key isn't here", msg.GetShares(), err)
	}
	nodes, err := records.Nodes(l.core.Store())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(nodes, func(n *pb.NodeRecord) bool { return n.GetId() == l.core.ID().String() })
	if i < 0 {
		t.Fatal("the leader has no node record")
	}
	to, err := records.WrapPublicKey(nodes[i])
	if err != nil {
		t.Fatal(err)
	}
	k, wrap, err := secrets.WrapRecord(later, l.core.ClusterFingerprint(), l.core.ID(), to)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.core.Write(k, wrap); err != nil {
		t.Fatal(err)
	}
	msg, err := stream.Receive()
	if err != nil || len(msg.GetShares()) != 1 || msg.GetShares()[0].GetPassword() != "pw" {
		t.Fatalf("the list after the key's wrap: %v, %v; want Media's login, its password opened", msg.GetShares(), err)
	}
}

// FollowMembers ends with an error at a list with a share login that breaks
// the rules, or one named twice.
func TestCheckListRefusesBadShareLogins(t *testing.T) {
	l := newListing(t, pb.NodeState_NODE_STATE_APPROVED)
	login := func(change func(*pb.ShareLogin)) *pb.ShareLogin {
		sh := &pb.ShareLogin{Id: mediaID, Name: "Media", Machine: "nas.example", Share: "media", User: "alice", Password: "pw"}
		change(sh)
		return sh
	}
	same := func(*pb.ShareLogin) {}
	for name, tc := range map[string]struct {
		shares []*pb.ShareLogin
		want   string
	}{
		"an ID in upper case": {[]*pb.ShareLogin{login(func(s *pb.ShareLogin) { s.Id = strings.ToUpper(mediaID) })}, "canonical"},
		"no password":         {[]*pb.ShareLogin{login(func(s *pb.ShareLogin) { s.Password = "" })}, "password is empty"},
		"a share named twice": {[]*pb.ShareLogin{login(same), login(same)}, "twice"},
	} {
		t.Run(name, func(t *testing.T) {
			addr := servePeer(t, l.server, withWorkloads{core: l.core, shares: tc.shares})
			err := join.FollowMembers(t.Context(), l.worker.ID, l.server.ID, peerClient(t, l.worker, addr), func(join.MemberList) error {
				t.Error("FollowMembers applied a list with a bad share login")
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("FollowMembers = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}
