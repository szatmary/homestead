package join

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/replication"
	"github.com/szatmary/homestead/internal/secretname"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// The member list of a worker (spec §13), which holds no store: a node that
// holds one serves it (Members), and the worker follows it (FollowMembers)
// and keeps it in members.json. Peers' addresses are kept apart, in
// peers.json, by every member.

// Members streams the member list to the calling node: see peer.proto. Only a
// node that holds a store serves it; it must be served behind
// transport.RequireNode. It sends the list when the call begins and again after
// every change to a node, workload, assignment, erase, share, cluster-folders
// or secret record, and checks before each send that the caller is still an
// approved member.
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
		if err := listChanged(ctx, stored); err != nil {
			return err
		}
	}
}

// listKinds holds the kinds of record whose change calls for the member list
// again: a secret's, for the value IDs the list carries, and a setting's.
var listKinds = map[store.Kind]bool{store.KindNode: true, store.KindWorkload: true, store.KindAssignment: true, store.KindErase: true, store.KindShare: true, store.KindClusterFolders: true, store.KindSecret: true, store.KindSetting: true}

// listChanged waits until stored announces a change to a record of
// listKinds, and takes every other change announced by then: the next list
// covers them. It returns Unavailable if ctx ends first, as when this node
// stops, or the store closes.
func listChanged(ctx context.Context, stored <-chan store.Record) error {
	changed := false
	for {
		var r store.Record
		var open bool
		if changed {
			select {
			case r, open = <-stored:
			default:
				return nil
			}
		} else {
			select {
			case <-ctx.Done():
				return connect.NewError(connect.CodeUnavailable, "join: Members: this node is stopping, or the caller has gone: call again")
			case r, open = <-stored:
			}
		}
		if !open {
			return connect.NewError(connect.CodeUnavailable, "join: Members: this node's store closed")
		}
		changed = changed || listKinds[r.Key.Kind]
	}
}

// memberList returns the member list as caller is sent it: every APPROVED
// and REMOVED node record in this node's store, and every live workload,
// assignment, erase, share and cluster-folders record, with their stamps, and the
// value IDs of the secrets caller's containers name (secretValueIDs). A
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
	shares, err := s.d.Store().List(store.KindShare)
	if err != nil {
		return nil, storeError(err)
	}
	for _, r := range shares {
		list.Shares = append(list.Shares, replication.ToProto(r))
	}
	clusterFolders, err := s.d.Store().List(store.KindClusterFolders)
	if err != nil {
		return nil, storeError(err)
	}
	for _, r := range clusterFolders {
		list.ClusterFolders = append(list.ClusterFolders, replication.ToProto(r))
	}
	if !approved {
		return nil, connect.NewError(connect.CodePermissionDenied, fmt.Sprintf(
			"join: Members: node %s is not an approved member, to which alone the member list is served", caller))
	}
	if list.SecretValueIds, err = s.secretValueIDs(caller, workloads, assignments); err != nil {
		return nil, err
	}
	if list.Settings, err = records.Settings(s.d.Store()); err != nil {
		return nil, storeError(err)
	}
	if list.DataLevel, err = records.ClusterLevel(s.d.Store()); err != nil {
		return nil, storeError(err)
	}
	return list, nil
}

// secretValueIDs returns the value ID that the record of each secret
// caller may have (namedFor) holds, in order of name: a secret whose record
// this node does not hold has none, so the container waits for it on the
// caller, and the record's arrival sends the list again (listKinds). It
// reads no value: caller asks for one when it needs it (SecretValue).
func (s *Server) secretValueIDs(caller uuid.UUID, workloads, assignments []store.Record) ([]*pb.SecretValueID, error) {
	named, err := namedFor(caller, workloads, assignments)
	if err != nil {
		return nil, err
	}
	ids, err := records.ValueIDs(s.d.Store(), named)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "join: Members: "+err.Error()).WithCause(err)
	}
	var listed []*pb.SecretValueID
	for _, name := range named {
		if id, ok := ids[name]; ok {
			listed = append(listed, &pb.SecretValueID{Name: name, ValueId: id})
		}
	}
	return listed, nil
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
	// Shares are the live share records the list carried, with their
	// stamps, in the order they were carried: the shares of the worker's
	// containers' Network folders, and of those it serves, and what a worker
	// that becomes leader-eligible seeds its store with.
	Shares []store.Record
	// ClusterFolders are the live cluster-folders records the list carried, with
	// their stamps, in the order they were carried: which node's copy is in charge
	// of the Cluster folders of each container, which the worker's containers
	// mount them from, and what a worker that becomes leader-eligible seeds its
	// store with.
	ClusterFolders []store.Record
	// SecretValueIDs are the value IDs of the secrets that the worker's own
	// containers name, by name: which Podman secret each container's file
	// names. The worker asks for a value when it needs one (SecretValue).
	SecretValueIDs map[string]string
	// Settings are the cluster's settings, as they apply.
	Settings *pb.ClusterSettings
	// DataLevel is the cluster's data level: 0 from a node of v0.1.0.
	DataLevel uint32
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
// self's as APPROVED, live workload, assignment, erase, share and cluster-folders
// records that records.Check accepts, and value IDs that
// checkSecretValueIDs accepts.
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
	shares, err := checkListed(store.KindShare, msg.GetShares())
	if err != nil {
		return MemberList{}, err
	}
	clusterFolders, err := checkListed(store.KindClusterFolders, msg.GetClusterFolders())
	if err != nil {
		return MemberList{}, err
	}
	valueIDs, err := checkSecretValueIDs(msg.GetSecretValueIds())
	if err != nil {
		return MemberList{}, err
	}
	settings := msg.GetSettings()
	if settings == nil {
		return MemberList{}, errors.New("join: the member list carries no settings")
	}
	for _, p := range records.PortSettings {
		var port uint32
		if set := *p.Field(settings); set != nil {
			port = *set
		}
		if err := records.CheckPort(port); err != nil {
			return MemberList{}, fmt.Errorf("join: the member list's %s: %w", p.Name, err)
		}
	}
	return MemberList{Settings: settings, DataLevel: msg.GetDataLevel(), Members: memberEntries(nodes), Records: recs, Workloads: workloads, Assignments: assignments, Erase: erase, Shares: shares, ClusterFolders: clusterFolders, SecretValueIDs: valueIDs}, nil
}

// checkSecretValueIDs returns the value IDs a member list carries, by
// secret. Each must be named once, by a name that the rule of secret names
// allows (records.CheckSecretName), outside the cluster's own, which no
// container names, with a value ID (records.CheckValueID). An error names
// the secret.
func checkSecretValueIDs(listed []*pb.SecretValueID) (map[string]string, error) {
	ids := make(map[string]string, len(listed))
	for _, v := range listed {
		name := v.GetName()
		if err := records.CheckSecretName(name); err != nil {
			return nil, fmt.Errorf("join: the member list carries the value ID of a secret whose name breaks the rule: %w", err)
		}
		var problem string
		switch _, twice := ids[name]; {
		case strings.HasPrefix(name, secretname.SystemPrefix):
			problem = "a value ID of " + name + ", one of the cluster's own, which no container names"
		case records.CheckValueID(v.GetValueId()) != nil:
			problem = "no valid value ID of " + name
		case twice:
			problem = "the value ID of " + name + " twice"
		default:
			ids[name] = v.GetValueId()
			continue
		}
		return nil, errors.New("join: the member list carries " + problem)
	}
	return ids, nil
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
