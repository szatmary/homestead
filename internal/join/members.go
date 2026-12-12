package join

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/replication"
	"github.com/szatmary/homestead/internal/shares"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// The member list of a worker (spec §13), which holds no store: a node that
// holds one serves it (Members), and the worker follows it (FollowMembers)
// and keeps it in members.json. Peers' addresses are kept apart, in
// peers.json, by every member.

// Members streams the member list to the calling node: see peer.proto. Only
// a node that holds a store serves it; it must be served behind
// transport.RequireNode. It sends the list when the call begins and again
// after every change to a node, workload, assignment, erase, share or key
// wrap record, and checks before each send that the caller is still an
// approved member. After a change to a key wrap, it brings this node's
// keyring up to date first: the store tells of the change before the node
// has applied it, and a password that opens with the new key would be left
// out of the list.
func (s *Server) Members(ctx context.Context, _ *pb.MembersRequest, stream pbconnect.PeerServiceMembersServerStream) error {
	caller, ok := transport.NodeFromContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeInternal, "join: Members names no calling node: it must be served behind transport.RequireNode")
	}
	// Subscribe before the first read, so no change is missed.
	stored, unsubscribe := s.d.Store().Subscribe()
	defer unsubscribe()
	for {
		list, err := s.memberList(caller)
		if err != nil {
			return err
		}
		if err := stream.Send(list); err != nil {
			return err
		}
		keys, err := listChanged(ctx, stored)
		if err != nil {
			return err
		}
		if keys {
			if err := s.d.RefreshKeyring(); err != nil {
				return connect.NewError(connect.CodeInternal, "join: Members: "+err.Error()).WithCause(err)
			}
		}
	}
}

// listKinds holds the kinds of record whose change calls for the member list
// again.
var listKinds = map[store.Kind]bool{store.KindNode: true, store.KindWorkload: true, store.KindAssignment: true, store.KindErase: true, store.KindShare: true, store.KindKeyWrap: true}

// listChanged waits until stored announces a change to a node, workload,
// assignment, erase, share or key wrap record, and takes every other change
// announced by then: the next list covers them. It reports whether a key
// wrap changed. It returns Unavailable if ctx ends first, as when this node
// stops, or the store closes.
func listChanged(ctx context.Context, stored <-chan store.Record) (keys bool, err error) {
	changed := false
	for {
		var r store.Record
		var open bool
		if changed {
			select {
			case r, open = <-stored:
			default:
				return keys, nil
			}
		} else {
			select {
			case <-ctx.Done():
				return false, connect.NewError(connect.CodeUnavailable, "join: Members: this node is stopping, or the caller has gone: call again")
			case r, open = <-stored:
			}
		}
		if !open {
			return false, connect.NewError(connect.CodeUnavailable, "join: Members: this node's store closed")
		}
		changed = changed || listKinds[r.Key.Kind]
		keys = keys || r.Key.Kind == store.KindKeyWrap
	}
}

// memberList returns the member list as caller is sent it: every APPROVED
// and REMOVED node record in this node's store, and every live workload,
// assignment and erase record, with their stamps, and the login of each
// share a container assigned to caller uses, as this node can open it. A
// caller whose own record is not among them as APPROVED is refused with
// PermissionDenied.
func (s *Server) memberList(caller uuid.UUID) (*pb.MembersResponse, error) {
	nodes, err := s.d.Store().List(store.KindNode)
	if err != nil {
		return nil, storeError(err)
	}
	list := &pb.MembersResponse{}
	approved := false
	for _, r := range nodes {
		n, err := records.CheckedNode(r)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, "join: Members: "+err.Error()).WithCause(err)
		}
		switch n.GetState() {
		case pb.NodeState_NODE_STATE_APPROVED:
			approved = approved || r.Key.ID == caller.String()
		case pb.NodeState_NODE_STATE_REMOVED:
		default:
			continue
		}
		list.Members = append(list.Members, replication.ToProto(r))
	}
	workloads, err := s.d.Store().List(store.KindWorkload)
	if err != nil {
		return nil, storeError(err)
	}
	for _, r := range workloads {
		list.Workloads = append(list.Workloads, replication.ToProto(r))
	}
	assignments, err := s.d.Store().List(store.KindAssignment)
	if err != nil {
		return nil, storeError(err)
	}
	for _, r := range assignments {
		list.Assignments = append(list.Assignments, replication.ToProto(r))
	}
	erase, err := s.d.Store().List(store.KindErase)
	if err != nil {
		return nil, storeError(err)
	}
	for _, r := range erase {
		list.Erase = append(list.Erase, replication.ToProto(r))
	}
	if list.Shares, err = s.d.ShareLoginsFor(caller); err != nil {
		return nil, storeError(err)
	}
	if !approved {
		return nil, connect.NewError(connect.CodePermissionDenied, fmt.Sprintf(
			"join: Members: node %s is not an approved member, to which alone the member list is served", caller))
	}
	return list, nil
}

// MemberList is one member list a store holder serves (Members), checked: as
// a worker keeps it, and as the store records it came from.
type MemberList struct {
	// Members are the APPROVED and REMOVED members, as members.json holds
	// them, in order of UUID, with no address known.
	Members []nodefiles.Member
	// Records are the node records the list carried, with their stamps, in
	// the order it carried them: what a worker that becomes leader-eligible
	// seeds its store with.
	Records []store.Record
	// Workloads are the live workload records the list carried, with their
	// stamps, in the order it carried them: what the worker's reconciler
	// runs, and what a worker that becomes leader-eligible seeds its store
	// with.
	Workloads []store.Record
	// Assignments are the live assignment records the list carried, with
	// their stamps, in the order it carried them: which of the workloads the
	// worker runs, and what a worker that becomes leader-eligible seeds its
	// store with.
	Assignments []store.Record
	// Erase are the live erase records the list carried, with their stamps,
	// in the order they were carried: the containers whose Local folders the
	// worker deletes, and what a worker that becomes leader-eligible seeds
	// its store with.
	Erase []store.Record
	// Shares are how the worker logs in to each share, by ID: its
	// containers' Remote folders.
	Shares map[string]*pb.ShareLogin
}

// Own returns the node record of node self that l carries, with its stamp;
// ok is false if l carries none.
func (l MemberList) Own(self uuid.UUID) (store.Record, bool) {
	for _, r := range l.Records {
		if r.Key.ID == self.String() {
			return r, true
		}
	}
	return store.Record{}, false
}

// FollowMembers follows the member list that node peer serves, with client
// (Members), for node self, a worker, and calls apply with each list it
// sends, checked (checkList), in order, until the stream or ctx ends, or
// apply returns an error. FollowMembers names peer on its call
// (transport.WithPeer).
//
// It returns nil only once ctx has ended. Any other ending is an error: the
// peer's, which carries its code, this node's own, or apply's, which it
// wraps.
func FollowMembers(ctx context.Context, self, peer uuid.UUID, client pbconnect.PeerServiceClient, apply func(MemberList) error) error {
	err := followMembers(transport.WithPeer(ctx, peer), self, client, apply)
	if ctx.Err() != nil {
		return nil
	}
	return fmt.Errorf("join: follow the member list of node %s: %w", peer, err)
}

// MembersOf returns the member list that node peer serves, with client, to
// node self, checked as FollowMembers checks each: the first the Members
// stream sends. It names peer on its call (transport.WithPeer).
func MembersOf(ctx context.Context, self, peer uuid.UUID, client pbconnect.PeerServiceClient) (MemberList, error) {
	var list MemberList
	errTaken := errors.New("the first list is taken")
	err := followMembers(transport.WithPeer(ctx, peer), self, client, func(l MemberList) error {
		list = l
		return errTaken
	})
	if !errors.Is(err, errTaken) {
		return MemberList{}, fmt.Errorf("join: read the member list of node %s: %w", peer, err)
	}
	return list, nil
}

// followMembers runs FollowMembers until the stream ends. It always returns
// an error.
func followMembers(ctx context.Context, self uuid.UUID, client pbconnect.PeerServiceClient, apply func(MemberList) error) error {
	stream, err := client.Members(ctx, &pb.MembersRequest{})
	if err != nil {
		return err
	}
	err = applyLists(self, stream, apply)
	if closeErr := stream.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("close the stream: %w", closeErr))
	}
	return err
}

// applyLists checks each list stream carries, and applies it, until
// receiving, checking or applying one fails. It always returns an error.
func applyLists(self uuid.UUID, stream pbconnect.PeerServiceMembersClientStream, apply func(MemberList) error) error {
	for {
		msg, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return errors.New("the peer ended the stream without saying why")
		}
		if err != nil {
			return err
		}
		list, err := checkList(self, msg)
		if err != nil {
			return err
		}
		if err := apply(list); err != nil {
			return err
		}
	}
}

// checkList checks msg, a member list sent to node self: it must hold live
// node records that records.Check accepts, each APPROVED or REMOVED, and
// self's as APPROVED, live workload, assignment and erase records that
// records.Check accepts, and share logins that checkLogins accepts.
func checkList(self uuid.UUID, msg *pb.MembersResponse) (MemberList, error) {
	recs, nodes, err := checkMembers("the member list carries", msg.GetMembers())
	if err != nil {
		return MemberList{}, err
	}
	for id, n := range nodes {
		if s := n.GetState(); s != pb.NodeState_NODE_STATE_APPROVED && s != pb.NodeState_NODE_STATE_REMOVED {
			return MemberList{}, fmt.Errorf("join: the member list carries node %s as %v, where only APPROVED and REMOVED nodes belong", id, s)
		}
	}
	if own, ok := nodes[self]; !ok || own.GetState() != pb.NodeState_NODE_STATE_APPROVED {
		return MemberList{}, fmt.Errorf("join: the member list carries no APPROVED record of this node, %s", self)
	}
	workloads, err := checkListed(store.KindWorkload, msg.GetWorkloads())
	if err != nil {
		return MemberList{}, err
	}
	assignments, err := checkListed(store.KindAssignment, msg.GetAssignments())
	if err != nil {
		return MemberList{}, err
	}
	erase, err := checkListed(store.KindErase, msg.GetErase())
	if err != nil {
		return MemberList{}, err
	}
	logins, err := checkLogins(msg.GetShares())
	if err != nil {
		return MemberList{}, err
	}
	return MemberList{Members: memberEntries(nodes), Records: recs, Workloads: workloads, Assignments: assignments, Erase: erase, Shares: logins}, nil
}

// checkLogins returns the share logins of a member list by ID, each of which
// must have an ID in canonical form, named once, and fields the rules of
// shares accept.
func checkLogins(listed []*pb.ShareLogin) (map[string]*pb.ShareLogin, error) {
	logins := make(map[string]*pb.ShareLogin, len(listed))
	for _, l := range listed {
		if id, err := uuid.Parse(l.GetId()); err != nil || id.String() != l.GetId() {
			return nil, fmt.Errorf("join: the member list carries a share whose ID %q is no UUID in canonical form", l.GetId())
		}
		if logins[l.GetId()] != nil {
			return nil, fmt.Errorf("join: the member list carries share %s twice", l.GetId())
		}
		for _, err := range []error{shares.CheckName(l.GetName()), shares.CheckMachine(l.GetMachine()), shares.CheckShare(l.GetShare()), shares.CheckUser(l.GetUser()), shares.CheckPassword(l.GetPassword())} {
			if err != nil {
				return nil, fmt.Errorf("join: the member list carries share %s: %w", l.GetId(), err)
			}
		}
		logins[l.GetId()] = l
	}
	return logins, nil
}

// checkListed decodes the records of kind in a member list, each of which
// must be a live record of that kind that records.Check accepts, and each
// named once: the reconciler's SetList expects that.
func checkListed(kind store.Kind, listed []*pb.Record) ([]store.Record, error) {
	recs := make([]store.Record, len(listed))
	named := make(map[string]bool, len(listed))
	for i, w := range listed {
		r, err := replication.FromProto(w)
		if err != nil {
			return nil, fmt.Errorf("join: the member list carries a %s record that %w", kind, err)
		}
		if r.Key.Kind != kind || r.Deleted {
			return nil, fmt.Errorf("join: the member list carries %s/%s, which is not a live %s record", r.Key.Kind, r.Key.ID, kind)
		}
		if named[r.Key.ID] {
			return nil, fmt.Errorf("join: the member list carries %s record %s twice", kind, r.Key.ID)
		}
		named[r.Key.ID] = true
		recs[i] = r
	}
	return recs, nil
}

// memberEntries returns the APPROVED and REMOVED members among nodes, node
// records by node, as members.json holds them, in order of UUID, with no
// address known: a worker's first list adds one (saveFirstMembers).
func memberEntries(nodes map[uuid.UUID]*pb.NodeRecord) []nodefiles.Member {
	var members []nodefiles.Member
	for id, n := range nodes {
		if s := n.GetState(); s == pb.NodeState_NODE_STATE_APPROVED || s == pb.NodeState_NODE_STATE_REMOVED {
			members = append(members, nodefiles.Member{ID: id, Name: n.GetName(), CertPublicKey: n.GetCertPublicKey(), State: s, Priority: n.GetPriority()})
		}
	}
	slices.SortFunc(members, func(a, b nodefiles.Member) int { return slices.Compare(a.ID[:], b.ID[:]) })
	return members
}
