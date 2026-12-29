package api

import (
	"cmp"
	"fmt"
	"net"
	"slices"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/rank"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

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
// store, and their standing and devices from its store, its membership table
// and its history.
func (s nodesService) view() (clusterView, error) {
	st, table := s.node.Store(), s.node.Table()
	recs, err := records.Nodes(st)
	if err != nil {
		return clusterView{}, err
	}
	recs = slices.DeleteFunc(recs, func(rec *pb.NodeRecord) bool {
		return rec.GetState() != pb.NodeState_NODE_STATE_PENDING && rec.GetState() != pb.NodeState_NODE_STATE_APPROVED
	})
	slices.SortFunc(recs, func(a, b *pb.NodeRecord) int { return nodeOrder(a.GetName(), a.GetId(), b.GetName(), b.GetId()) })
	sight := sight{
		self:       s.node.ID(),
		selfReport: s.node.SelfReport(),
		now:        s.node.Clock().Now(),
		connected:  map[uuid.UUID]bool{},
		ports:      map[uuid.UUID]string{s.node.ID(): s.port},
		skewed:     map[string]bool{},
	}
	if sight.dataKey, _, err = records.Setting(st, records.SettingCurrentDataKey); err != nil {
		return clusterView{}, err
	}
	if sight.devices, err = s.deviceSight(recs, sight.selfReport); err != nil {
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

// localAddress is where a node is reached at port by name: its hostname
// under .local, which its certificates name.
func localAddress(hostname, port string) string {
	return net.JoinHostPort(hostname+".local", port)
}

// leaderAmong returns the record of the node that leads, as n sees it, among
// nodes, the records of n's store; nil if no node leads. The member view
// that chose the leader follows the store, so a leader just removed may be
// chosen still, for a moment, by a view the store is ahead of: such a leader
// is none, for no answer names a node that is not APPROVED.
func leaderAmong(n Node, nodes []*pb.NodeRecord) *pb.NodeRecord {
	id, ok := n.Leader()
	if !ok {
		return nil
	}
	for _, rec := range nodes {
		if rec.GetId() == id.String() && rec.GetState() == pb.NodeState_NODE_STATE_APPROVED {
			return rec
		}
	}
	return nil
}

// nodeOrder orders two nodes, each given by its name and its ID, as every
// list of nodes the API gives is ordered: by name, then by ID.
func nodeOrder(aName, aID, bName, bID string) int {
	return cmp.Or(cmp.Compare(aName, bName), cmp.Compare(aID, bID))
}

// sight is what one view finds out once, of every node at the same moment.
type sight struct {
	self       uuid.UUID
	selfReport membership.Report // this node's own report
	now        time.Time
	connected  map[uuid.UUID]bool   // the peers connected now (membership.Table.Connected)
	ports      map[uuid.UUID]string // the port of each node whose address this node knows
	skewed     map[string]bool      // the ids of the nodes in a skewed pair
	dataKey    string               // the id of the current data key; empty while the store names none
	devices    deviceSight
}

// deviceSight is what a view's rows of devices are made from (deviceRows).
type deviceSight struct {
	listings []devices.Listing    // the devices that count (deviceListings)
	shares   []devices.Share      // every share, by name
	users    map[string][]string  // the containers whose definition names each share, by name
	names    map[uuid.UUID]string // the name of each node
}

// deviceSight returns what the rows of the devices of recs' nodes are made
// from, now: self is this node's own report.
func (s nodesService) deviceSight(recs []*pb.NodeRecord, self membership.Report) (deviceSight, error) {
	st := s.node.Store()
	shares, err := records.Devices(st)
	if err != nil {
		return deviceSight{}, err
	}
	ws, err := records.Workloads(st)
	if err != nil {
		return deviceSight{}, err
	}
	d := deviceSight{listings: s.deviceListings(recs, self), shares: shares, users: map[string][]string{}, names: map[uuid.UUID]string{}}
	for _, w := range ws {
		for _, name := range w.Devices {
			d.users[name] = append(d.users[name], w.Name)
		}
	}
	for _, rec := range recs {
		// records.Nodes checked that the id is a UUID in canonical form.
		d.names[uuid.MustParse(rec.GetId())] = rec.GetName()
	}
	return d, nil
}

// rows returns node's rows of devices (deviceRows).
func (d deviceSight) rows(node uuid.UUID) []*pb.NodeDevice {
	return deviceRows(node, d.listings, d.shares, d.users, d.names)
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
		n.DiskEncryption, n.DiskEncryptionReason = diskStateOf(nodeinfo.DiskStateOf(rec.GetFacts()))
		n.JoinCode = rec.GetJoinCode()
		podman := rec.GetPendingPodman()
		n.DefaultPriority = rank.DefaultPriority(rec.GetFacts().GetBattery(), rec.GetFacts().GetDiskEncryption(), podman.GetOk())
		// A PENDING node sends no heartbeat: its checks are the Podman check
		// it reported with its join, which Approve gates leader-eligible on.
		if podman != nil {
			n.Checks = []*pb.DoctorCheck{{Name: doctor.PodmanCheck, Ok: podman.GetOk(), Found: podman.GetFound(), Fix: podman.GetFix()}}
		}
		return n, nil
	}
	// records.Nodes checked that the id is a UUID in canonical form.
	id := uuid.MustParse(rec.GetId())
	n.Priority = rec.GetPriority()
	if port, ok := sight.ports[id]; ok {
		n.Address = "https://" + localAddress(rec.GetHostname(), port)
	}
	if latest, ok := s.history.Latest(id); ok {
		n.Usage = sampleOf(latest)
	}
	n.Leader = n.GetId() == leader
	n.Ranked = records.IsReplicator(rec)
	n.Builds = records.Builds(rec)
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
		n.Checks = checksOf(sight.selfReport.Checks)
		n.Version = sight.selfReport.Version
		n.DiskEncryption, n.DiskEncryptionReason = diskStateOf(sight.selfReport.Disk)
		n.ReportedTime = timestamppb.New(sight.now)
		n.Eligible = n.Ranked && s.node.Eligible()
	} else {
		n.Connected = sight.connected[id]
		if p, heard := s.node.Table().Peer(id); heard {
			n.Checks = checksOf(p.Checks)
			n.Version = p.Version
			n.DiskEncryption, n.DiskEncryptionReason = diskStateOf(p.Disk)
			n.ReportedTime = timestamppb.New(p.Wall)
			n.LastHeard = timestamppb.New(p.LastSeen)
			// A node that is not connected leads no one now, whatever its
			// last heartbeat said.
			n.Eligible = n.Ranked && n.Connected && p.Eligible
		} else {
			n.DiskEncryption, n.DiskEncryptionReason = pb.DiskEncryption_DISK_ENCRYPTION_UNKNOWN, "not heard from yet"
		}
	}
	n.InProbation = n.Ranked && n.Connected && !n.Eligible && !n.Skewed && !n.MissingDataKey
	n.Devices = sight.devices.rows(id)
	return n, nil
}

// diskStateOf returns the disk encryption and reason that a Node carries for the
// state d that a node reported: never UNSPECIFIED, which only a daemon built
// before the field sends.
func diskStateOf(d nodeinfo.DiskState) (pb.DiskEncryption, string) {
	if d.Encryption == pb.DiskEncryption_DISK_ENCRYPTION_UNSPECIFIED {
		return pb.DiskEncryption_DISK_ENCRYPTION_UNKNOWN, "its Homestead doesn't report it"
	}
	return d.Encryption, d.Reason
}

// missesDataKey reports whether this node's store holds no live wrap of the
// current data key, dataKey, for node id (spec §8): while the store names no
// current data key, as secrets.Keyring.HeldCurrent finds, no node holds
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
