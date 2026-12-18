package join

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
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

// Members streams the member list to the calling node: see peer.proto. Only
// a node that holds a store serves it; it must be served behind
// transport.RequireNode. It sends the list when the call begins and again
// after every change to a node, workload, assignment, erase, share, synced or
// secret record, and checks before each send that the caller is still an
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
		list, err := s.memberList(ctx, caller)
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
// again: a secret's, for the values the list carries.
var listKinds = map[store.Kind]bool{store.KindNode: true, store.KindWorkload: true, store.KindAssignment: true, store.KindErase: true, store.KindShare: true, store.KindSynced: true, store.KindSecret: true}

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
// assignment, erase, share and synced record, with their stamps, and the
// values of the secrets caller's containers name (secretValues). A caller
// whose own record is not among them as APPROVED is refused with
// PermissionDenied, before any value is read.
func (s *Server) memberList(ctx context.Context, caller uuid.UUID) (*pb.MembersResponse, error) {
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
	synced, err := s.d.Store().List(store.KindSynced)
	if err != nil {
		return nil, storeError(err)
	}
	for _, r := range synced {
		list.Synced = append(list.Synced, replication.ToProto(r))
	}
	if !approved {
		return nil, connect.NewError(connect.CodePermissionDenied, fmt.Sprintf(
			"join: Members: node %s is not an approved member, to which alone the member list is served", caller))
	}
	if list.SecretValues, err = s.secretValues(ctx, caller, workloads, assignments); err != nil {
		return nil, err
	}
	return list, nil
}

// secretValues returns the value of each secret that a container among
// workloads names, if one of assignments assigns it to caller, as this node
// reads it (Deps.ListedSecretValue), with its value ID, in order of name: of no
// other secret, and so never of one of the cluster's own, which no
// container may name (records.Check). A secret this node has no value to
// give of, as one whose record it does not hold, or whose value is lost, is
// left out: the container waits for it on the caller, and the arrival of a
// record, as of a new value, sends the list again (listKinds). A value this
// node can't read, as one sealed under a data key it does not hold, or
// while the KV can't be reached, is Unavailable, naming the secret: the
// caller follows the list again later, or from another node.
func (s *Server) secretValues(ctx context.Context, caller uuid.UUID, workloads, assignments []store.Record) ([]*pb.SecretValue, error) {
	assigned := map[string]bool{} // the containers assigned to caller
	for _, r := range assignments {
		a, err := records.CheckedAssignment(r)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, "join: Members: "+err.Error()).WithCause(err)
		}
		if slices.Contains(a.Nodes, caller) {
			assigned[a.Name] = true
		}
	}
	named := map[string]bool{}
	for _, r := range workloads {
		if !assigned[r.Key.ID] {
			continue
		}
		w, err := records.CheckedWorkload(r)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, "join: Members: "+err.Error()).WithCause(err)
		}
		for _, use := range w.Secrets {
			named[use.Name] = true
		}
	}
	var values []*pb.SecretValue
	for _, name := range slices.Sorted(maps.Keys(named)) {
		value, valueID, ok, err := s.d.ListedSecretValue(ctx, name)
		switch {
		case err != nil:
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Sprintf(
				"join: Members: this node can't read the secret %s, which a container of node %s names: %v", name, caller, err)).WithCause(err)
		case ok:
			values = append(values, &pb.SecretValue{Name: name, Value: value, ValueId: valueID})
		}
	}
	return values, nil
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
	// containers' Remote folders, and of those it serves, and what a worker
	// that becomes leader-eligible seeds its store with.
	Shares []store.Record
	// Synced are the live synced records the list carried, with their
	// stamps, in the order they were carried: which node's copy is in
	// charge of the Synced folders of each container, which the worker's
	// containers mount them from, and what a worker that becomes
	// leader-eligible seeds its store with.
	Synced []store.Record
	// SecretValues are the values of the secrets that the worker's own
	// containers name, opened, by name: what the worker keeps in memory
	// alone, and never on disk.
	SecretValues map[string]SecretValue
}

// SecretValue is the value of a secret, opened, as a member list carries it
// to a worker whose containers name it, and its value ID, which each new
// value changes. Printed with fmt, whatever the verb, or logged with
// log/slog, it shows its value ID alone, never its value.
type SecretValue struct {
	Value   []byte
	ValueID string
}

// Format writes the value ID alone, whatever the verb and flags.
func (v SecretValue) Format(f fmt.State, _ rune) { io.WriteString(f, v.ValueID) }

// LogValue is the value ID alone.
func (v SecretValue) LogValue() slog.Value { return slog.StringValue(v.ValueID) }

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
// self's as APPROVED, live workload, assignment, erase, share and synced
// records that records.Check accepts, and secret values that
// checkSecretValues accepts.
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
	synced, err := checkListed(store.KindSynced, msg.GetSynced())
	if err != nil {
		return MemberList{}, err
	}
	values, err := checkSecretValues(msg.GetSecretValues())
	if err != nil {
		return MemberList{}, err
	}
	return MemberList{Members: memberEntries(nodes), Records: recs, Workloads: workloads, Assignments: assignments, Erase: erase, Shares: shares, Synced: synced, SecretValues: values}, nil
}

// checkSecretValues returns the secret values a member list carries, by
// name. Each must be named once, by a name that the rule of secret names
// allows (records.CheckSecretName), outside the cluster's own, which no
// worker holds; with a value of 1 to records.MaxSecretBytes bytes, and a
// value ID (records.CheckValueID). An error names the secret, and never
// holds its value.
func checkSecretValues(listed []*pb.SecretValue) (map[string]SecretValue, error) {
	values := make(map[string]SecretValue, len(listed))
	for _, v := range listed {
		name, n := v.GetName(), len(v.GetValue())
		if err := records.CheckSecretName(name); err != nil {
			return nil, fmt.Errorf("join: the member list carries the value of a secret whose name breaks the rule: %w", err)
		}
		var problem string
		switch _, twice := values[name]; {
		case strings.HasPrefix(name, secretname.SystemPrefix):
			problem = "the value of " + name + ", one of the cluster's own, which no worker holds"
		case n == 0:
			problem = "an empty value of " + name
		case n > records.MaxSecretBytes:
			problem = fmt.Sprintf("a value of %s of %d bytes, more than the %d a secret may hold", name, n, records.MaxSecretBytes)
		case records.CheckValueID(v.GetValueId()) != nil:
			problem = "the value of " + name + " without a valid value ID"
		case twice:
			problem = "the value of " + name + " twice"
		default:
			values[name] = SecretValue{Value: v.GetValue(), ValueID: v.GetValueId()}
			continue
		}
		return nil, errors.New("join: the member list carries " + problem)
	}
	return values, nil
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
