package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/rank"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// nodesService is NodesService: the cluster's nodes, their usage and their
// standing, as this node sees them (spec §12, §14, §16), and the changes a
// user makes to them.
type nodesService struct {
	node    Node
	joins   *join.Server
	history *nodeinfo.History
	port    string // the port of this node's own web page
	errs    Errors
}

func (s nodesService) List(context.Context, *pb.NodesServiceListRequest) (*pb.NodesServiceListResponse, error) {
	v, err := s.view()
	if err != nil {
		return nil, err
	}
	return &pb.NodesServiceListResponse{Nodes: v.nodes}, nil
}

func (s nodesService) Get(_ context.Context, req *pb.NodesServiceGetRequest) (*pb.NodesServiceGetResponse, error) {
	id, err := nodeID(req.GetId())
	if err != nil {
		return nil, err
	}
	v, err := s.view()
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(v.nodes, func(n *pb.Node) bool { return n.GetId() == id.String() })
	if i < 0 {
		return nil, connect.Errorf(connect.CodeNotFound, "api: no PENDING or APPROVED node is %s", id)
	}
	return &pb.NodesServiceGetResponse{Node: v.nodes[i]}, nil
}

// History returns the samples History holds of a PENDING or APPROVED node:
// none of a PENDING one, which sends no heartbeat.
func (s nodesService) History(_ context.Context, req *pb.NodesServiceHistoryRequest) (*pb.NodesServiceHistoryResponse, error) {
	id, err := nodeID(req.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.requireState(id, pb.NodeState_NODE_STATE_PENDING, pb.NodeState_NODE_STATE_APPROVED); err != nil {
		return nil, err
	}
	resp := &pb.NodesServiceHistoryResponse{}
	for _, u := range s.history.Get(id) {
		resp.Samples = append(resp.Samples, usageOf(u))
	}
	return resp, nil
}

func (s nodesService) Approve(_ context.Context, req *pb.NodesServiceApproveRequest) (*pb.NodesServiceApproveResponse, error) {
	id, err := nodeID(req.GetId())
	if err != nil {
		return nil, err
	}
	if err := checkPriority(req.GetPriority()); err != nil {
		return nil, err
	}
	if err := s.joins.Approve(id, req.GetPriority()); err != nil {
		return nil, err
	}
	return &pb.NodesServiceApproveResponse{}, nil
}

func (s nodesService) Reject(_ context.Context, req *pb.NodesServiceRejectRequest) (*pb.NodesServiceRejectResponse, error) {
	id, err := nodeID(req.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.joins.Reject(id); err != nil {
		return nil, err
	}
	return &pb.NodesServiceRejectResponse{}, nil
}

// Remove removes an APPROVED node. The node removes a node REMOVED already
// as a no-op, and refuses a PENDING one with an error of its own, but the
// API answers both NotFound, as public.proto states: Remove checks the
// node's state first, in the leader's store, which no other node writes.
func (s nodesService) Remove(_ context.Context, req *pb.NodesServiceRemoveRequest) (*pb.NodesServiceRemoveResponse, error) {
	id, err := nodeID(req.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.requireState(id, pb.NodeState_NODE_STATE_APPROVED); err != nil {
		return nil, err
	}
	confirmed, err := s.handedOff(s.node.RemoveNode(id))
	if err != nil {
		return nil, err
	}
	return &pb.NodesServiceRemoveResponse{Confirmed: confirmed}, nil
}

func (s nodesService) Update(_ context.Context, req *pb.NodesServiceUpdateRequest) (*pb.NodesServiceUpdateResponse, error) {
	id, err := nodeID(req.GetId())
	if err != nil {
		return nil, err
	}
	if req.Name == nil && req.Priority == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "api: the update sets neither a name nor a priority")
	}
	if req.Name != nil {
		if err := records.CheckName(req.GetName()); err != nil {
			return nil, connect.Errorf(connect.CodeInvalidArgument, "api: the node's name: %v", err)
		}
	}
	if req.Priority != nil {
		if err := checkPriority(req.GetPriority()); err != nil {
			return nil, err
		}
	}
	confirmed, err := s.handedOff(s.node.UpdateMember(id, req.Name, req.Priority))
	if err != nil {
		return nil, err
	}
	return &pb.NodesServiceUpdateResponse{Confirmed: confirmed}, nil
}

// handedOff returns the outcome of a change that may end the leader's own
// eligibility, and so hand its role off first (spec §12, "Role changes"),
// from err, the change's error: confirmed is true when the change is
// complete, and false when it is written but no peer confirmed it in time
// (Errors.HandoffUnconfirmed), which is no error. Any other error is the
// change's.
func (s nodesService) handedOff(err error) (confirmed bool, _ error) {
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, s.errs.HandoffUnconfirmed):
		return false, nil
	default:
		return false, err
	}
}

// requireState returns nil if this node's store holds node id in one of
// states, and NotFound, saying what it holds, if not.
func (s nodesService) requireState(id uuid.UUID, states ...pb.NodeState) error {
	rec, ok, err := records.Node(s.node.Store(), id)
	if err != nil {
		return err
	}
	if !ok {
		return connect.Errorf(connect.CodeNotFound, "api: the cluster holds no node %s", id)
	}
	if !slices.Contains(states, rec.GetState()) {
		return connect.Errorf(connect.CodeNotFound, "api: node %s is %v, not %v", id, rec.GetState(), states)
	}
	return nil
}

// nodeID parses s, the id of a node that a request names: any but a node's
// id (ca.ParseNodeID) is InvalidArgument.
func nodeID(s string) (uuid.UUID, error) {
	id, err := ca.ParseNodeID(s)
	if err != nil {
		return uuid.Nil, connect.Errorf(connect.CodeInvalidArgument, "api: the node's id: %v", err)
	}
	return id, nil
}

// checkPriority returns InvalidArgument unless p is a priority a node may be
// given (rank.PriorityValue): UNSPECIFIED is not.
func checkPriority(p pb.Priority) error {
	if _, _, err := rank.PriorityValue(p); err != nil {
		return connect.Errorf(connect.CodeInvalidArgument, "api: the priority: %v", err)
	}
	return nil
}

// Watch sends the cluster as it stands, then each change, as public.proto
// states, until the call ends. A node change, or a change of the key wraps
// or settings, is seen as its record is stored; a change of the peers that
// leader choice and the skewed pairs follow, as the membership table
// reports it (OnChange); and every membership.Interval the rest, which
// nothing reports: usage samples, and this node's own eligibility, which
// its probation's end changes.
//
// The call's context is the node's, for the run of its tasks it came in
// (daemon.Core): when the node stops, or its role changes, the context ends,
// and Watch with it, before the node releases its store. The caller calls
// Watch again, and the node that serves it then, or forwards it, starts
// over. Watch starts no goroutine.
func (s nodesService) Watch(ctx context.Context, _ *pb.NodesServiceWatchRequest, stream pbconnect.NodesServiceWatchServerStream) error {
	stored, unsubscribe := s.node.Store().Subscribe()
	defer unsubscribe()
	tick := s.node.Clock().NewTicker(membership.Interval)
	defer tick.Stop()
	changed := s.node.Table().OnChange()
	sent, err := s.view()
	if err != nil {
		return err
	}
	if err := stream.Send(&pb.NodesServiceWatchResponse{Event: &pb.NodesServiceWatchResponse_Snapshot{Snapshot: sent.snapshot()}}); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return connect.NewError(connect.CodeUnavailable, "api: the node ended the stream, as it stops or changes its role: call Watch again")
		case r, ok := <-stored:
			if !ok {
				return errors.New("api: Watch: the store closed while the call was live")
			}
			if !viewed[r.Key.Kind] {
				continue
			}
		case <-changed:
			changed = s.node.Table().OnChange()
		case <-tick.C():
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

// viewed holds the kinds of record a view reads: a record of another kind
// changes no view.
var viewed = map[store.Kind]bool{store.KindNode: true, store.KindKeyWrap: true, store.KindSetting: true}

// clusterView is the cluster as this node sees it at one moment: what List
// returns, and what Watch reports.
type clusterView struct {
	nodes   []*pb.Node       // every PENDING and APPROVED node, ordered by name, then id
	leader  string           // the leader's id; empty when no node leads
	skewed  []*pb.SkewedPair // every skewed pair of two of nodes, in order of node_a_id, then node_b_id
	missing []string         // the ids of the nodes missing the data key, sorted
}

func (v clusterView) snapshot() *pb.ClusterSnapshot {
	return &pb.ClusterSnapshot{Nodes: v.nodes, LeaderId: v.leader, SkewedPairs: v.skewed, MissingDataKeyIds: v.missing}
}

// view returns the cluster as this node sees it now: its nodes from its
// store, and their standing from its store, its membership table and its
// history.
func (s nodesService) view() (clusterView, error) {
	st, table := s.node.Store(), s.node.Table()
	recs, err := records.Nodes(st)
	if err != nil {
		return clusterView{}, err
	}
	recs = slices.DeleteFunc(recs, func(rec *pb.NodeRecord) bool {
		return rec.GetState() != pb.NodeState_NODE_STATE_PENDING && rec.GetState() != pb.NodeState_NODE_STATE_APPROVED
	})
	slices.SortFunc(recs, func(a, b *pb.NodeRecord) int {
		return cmp.Or(cmp.Compare(a.GetName(), b.GetName()), cmp.Compare(a.GetId(), b.GetId()))
	})
	sight := sight{
		self:      s.node.ID(),
		now:       s.node.Clock().Now(),
		connected: map[uuid.UUID]bool{},
		ports:     map[uuid.UUID]string{s.node.ID(): s.port},
		skewed:    map[string]bool{},
	}
	if sight.dataKey, _, err = records.Setting(st, records.SettingCurrentDataKey); err != nil {
		return clusterView{}, err
	}
	for _, p := range table.Connected() {
		sight.connected[p.From] = true
	}
	for _, a := range table.KnownAddrs() {
		_, port, err := net.SplitHostPort(a.Addr)
		if err != nil {
			return clusterView{}, fmt.Errorf("api: the address the membership table holds of node %s: %w", a.ID, err)
		}
		sight.ports[a.ID] = port
	}

	var v clusterView
	if leader := leaderAmong(s.node, recs); leader != nil {
		v.leader = leader.GetId()
	}
	listed := map[string]bool{}
	for _, rec := range recs {
		listed[rec.GetId()] = true
	}
	for _, p := range table.SkewedPairs() {
		a, b := p.A.String(), p.B.String()
		if listed[a] && listed[b] {
			v.skewed = append(v.skewed, &pb.SkewedPair{NodeAId: a, NodeBId: b})
			sight.skewed[a], sight.skewed[b] = true, true
		}
	}
	for _, rec := range recs {
		n, err := s.nodeOf(rec, sight, v.leader)
		if err != nil {
			return clusterView{}, err
		}
		v.nodes = append(v.nodes, n)
		if n.GetMissingDataKey() {
			v.missing = append(v.missing, n.GetId())
		}
	}
	slices.Sort(v.missing)
	return v, nil
}

// sight is what one view finds out once, of every node at the same moment.
type sight struct {
	self      uuid.UUID
	now       time.Time
	connected map[uuid.UUID]bool   // the peers connected now (membership.Table.Connected)
	ports     map[uuid.UUID]string // the port of each node whose address this node knows
	skewed    map[string]bool      // the ids of the nodes in a skewed pair
	dataKey   string               // the id of the current data key; empty while the store names none
}

// nodeOf returns the node whose record is rec, as this node sees it in
// sight, when the node whose id is leader leads.
func (s nodesService) nodeOf(rec *pb.NodeRecord, sight sight, leader string) (*pb.Node, error) {
	n := &pb.Node{
		Id:       rec.GetId(),
		Name:     rec.GetName(),
		Hostname: rec.GetHostname(),
		State:    rec.GetState(),
		Facts:    factsOf(rec.GetFacts()),
	}
	if rec.GetState() == pb.NodeState_NODE_STATE_PENDING {
		n.JoinCode = rec.GetJoinCode()
		n.DefaultPriority = rank.DefaultPriority(rec.GetFacts().GetBattery())
		return n, nil
	}
	// records.Nodes checked that the id is a UUID in canonical form.
	id := uuid.MustParse(rec.GetId())
	n.Priority = rec.GetPriority()
	if port, ok := sight.ports[id]; ok {
		n.Address = "https://" + net.JoinHostPort(rec.GetHostname()+".local", port)
	}
	if u, ok := s.history.Latest(id); ok {
		n.Usage = usageOf(u)
	}
	n.Leader = n.GetId() == leader
	n.Ranked = records.IsReplicator(rec)
	n.Skewed = sight.skewed[n.GetId()]
	if n.Ranked {
		missing, err := s.missesDataKey(id, sight.dataKey)
		if err != nil {
			return nil, err
		}
		n.MissingDataKey = missing
	}
	if id == sight.self {
		n.Connected = true
		n.ReportedTime = timestamppb.New(sight.now)
		n.Eligible = n.Ranked && s.node.Eligible()
	} else {
		n.Connected = sight.connected[id]
		if p, heard := s.node.Table().Peer(id); heard {
			n.ReportedTime = timestamppb.New(p.Wall)
			n.LastHeard = timestamppb.New(p.LastSeen)
			// A node that is not connected leads no one now, whatever its
			// last heartbeat said.
			n.Eligible = n.Ranked && n.Connected && p.Eligible
		}
	}
	n.InProbation = n.Ranked && n.Connected && !n.Eligible && !n.Skewed && !n.MissingDataKey
	return n, nil
}

// missesDataKey reports whether this node's store holds no live wrap of the
// current data key, dataKey, for node id (spec §8): while the store names no
// current data key, as secrets.Keyring.HoldsCurrent finds, no node holds
// one.
func (s nodesService) missesDataKey(id uuid.UUID, dataKey string) (bool, error) {
	if dataKey == "" {
		return true, nil
	}
	_, ok, err := s.node.Store().Get(store.Key{Kind: store.KindKeyWrap, ID: records.KeyWrapID(dataKey, id)})
	if err != nil {
		return false, fmt.Errorf("api: read the wrap of the data key for node %s: %w", id, err)
	}
	return !ok, nil
}

// changes returns the events that bring a caller that holds old to new, in
// the order public.proto states: node events; then leader_id, skew and
// missing_data_key events; then node_left_id events; and last, usage events,
// for the nodes that changed only in their usage.
func changes(old, new clusterView) []*pb.NodesServiceWatchResponse {
	var events []*pb.NodesServiceWatchResponse
	before := map[string]*pb.Node{}
	for _, n := range old.nodes {
		before[n.GetId()] = n
	}
	after := map[string]bool{}
	whole := map[string]bool{} // the nodes sent whole, in node events
	for _, n := range new.nodes {
		after[n.GetId()] = true
		if was := before[n.GetId()]; was == nil || !proto.Equal(withoutLive(was), withoutLive(n)) {
			whole[n.GetId()] = true
			events = append(events, &pb.NodesServiceWatchResponse{Event: &pb.NodesServiceWatchResponse_Node{Node: n}})
		}
	}
	if old.leader != new.leader {
		events = append(events, &pb.NodesServiceWatchResponse{Event: &pb.NodesServiceWatchResponse_LeaderId{LeaderId: new.leader}})
	}
	if !slices.EqualFunc(old.skewed, new.skewed, func(a, b *pb.SkewedPair) bool { return proto.Equal(a, b) }) {
		events = append(events, &pb.NodesServiceWatchResponse{Event: &pb.NodesServiceWatchResponse_Skew{Skew: &pb.SkewChange{Pairs: new.skewed}}})
	}
	if !slices.Equal(old.missing, new.missing) {
		events = append(events, &pb.NodesServiceWatchResponse{Event: &pb.NodesServiceWatchResponse_MissingDataKey{MissingDataKey: &pb.MissingDataKeyChange{NodeIds: new.missing}}})
	}
	for _, n := range old.nodes {
		if !after[n.GetId()] {
			events = append(events, &pb.NodesServiceWatchResponse{Event: &pb.NodesServiceWatchResponse_NodeLeftId{NodeLeftId: n.GetId()}})
		}
	}
	for _, n := range new.nodes {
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

// factsOf returns f, a node record's facts, as the API reports them.
func factsOf(f *pb.Facts) *pb.NodeFacts {
	out := &pb.NodeFacts{
		Os:            f.GetOs(),
		OsVersion:     f.GetOsVersion(),
		CpuModel:      f.GetCpuModel(),
		Cores:         f.GetCores(),
		Arch:          f.GetArch(),
		MemTotalBytes: f.GetMemBytes(),
		GpuModel:      f.GetGpuModel(),
		Battery:       f.GetBattery(),
		Wired:         f.GetWired(),
	}
	for _, d := range f.GetDisks() {
		out.Disks = append(out.Disks, &pb.NodeDisk{Mount: d.GetMount(), TotalBytes: d.GetTotalBytes()})
	}
	return out
}

// usageOf returns u, a usage sample, as the API reports it.
func usageOf(u nodeinfo.Usage) *pb.NodeUsage {
	out := &pb.NodeUsage{
		At:           timestamppb.New(u.At),
		CpuPercent:   u.CPUPercent,
		MemUsedBytes: u.MemUsed,
		Gpu:          gpuOf(u.GPU),
	}
	for _, d := range u.Disks {
		out.Disks = append(out.Disks, &pb.NodeDiskUsage{Mount: d.Mount, UsedBytes: d.Used, TotalBytes: d.Total})
	}
	return out
}

// gpuOf returns g, a sample's GPU reading, as the API reports it: a sample
// with no reading has its GPU unavailable, a value of its own, never a
// reading of zero.
func gpuOf(g nodeinfo.GPUUsage) *pb.GpuUsage {
	if !g.Available {
		return &pb.GpuUsage{Reading: &pb.GpuUsage_Unavailable{Unavailable: &emptypb.Empty{}}}
	}
	return &pb.GpuUsage{Reading: &pb.GpuUsage_Measured{Measured: &pb.GpuMeasurement{Percent: g.Percent, MemUsedBytes: g.MemUsed}}}
}
