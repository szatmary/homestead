// Package membership tracks which peers this node is connected to, by
// heartbeats, and chooses the leader (spec section 12). Each node sends every
// peer whose address it knows a heartbeat every Interval; a peer heard from
// within DownAfter, in either direction, is connected. A peer whose wall clock
// differs from this node's by more than skewLimit, or that says it is
// resyncing, is skewed, and counts for nothing in leader choice. So does a
// peer whose build is behind the cluster's data level, as one of an older
// release that was off, or set back, while the others were updated: it can't
// take the cluster's records, so it would lead from an old store. Each
// heartbeat reports the peers its sender counts skewed, so every node knows
// every skewed pair, its own and its peers' (spec section 12, "Visibility"). A
// peer's rank comes from the priority that this node's own member view records
// for it, never from the peer itself. The leader is the lowest-ranked eligible
// node among this node and its connected peers that are neither skewed nor
// behind.
package membership

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/rank"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
)

const (
	// Interval is how often a node sends each peer a heartbeat.
	Interval = 2 * time.Second
	// DownAfter is how long a peer may go unheard before it is down.
	DownAfter = 10 * time.Second
	// skewLimit is how far a peer's wall clock may be from this node's
	// before the pair is skewed.
	skewLimit = 10 * time.Minute
)

// PeerAddr is where a node can be called: Addr is a node address, as
// transport.ParseNodeAddr defines it. The table keeps it in canonical form.
type PeerAddr struct {
	ID   uuid.UUID
	Addr string
}

// Report is what a node says about itself in its heartbeats. It never holds
// the node's priority: each node reads its peers' priorities from its own
// member view (spec section 12, "Rank").
type Report struct {
	// Tier is the node's capability tier, 1 to 4, as rank.Tier computed it
	// at daemon start. Every node reports one, workers included.
	Tier int
	// Eligible says the node may lead now. Only a ranked node can be, and a
	// peer that says it is counts only if this node's member view ranks it.
	Eligible bool
	// Leader is the node the sender believes leads, or uuid.Nil for none.
	Leader uuid.UUID
	// Usage is the node's latest usage sample.
	Usage nodeinfo.Sample
	// Resyncing says the node's own latest stamp is more than skewLimit
	// ahead of its wall clock, and it is re-syncing its store (spec section
	// 12, "A clock that was ahead"). Its peers treat it as skewed until a
	// heartbeat no longer says so.
	Resyncing bool
	// Checks are the node's latest Doctor checks; none until the Doctor has
	// run. Like Usage, they are no table change (Table.OnChange): the
	// page's watches wake on every heartbeat interval anyway.
	Checks []doctor.Check
	// Workloads are the states of the containers in the node's current
	// list, one each. Like Checks, they are no table change.
	Workloads []workload.Status
	// Version is the node's build: Main.Version from
	// runtime/debug.ReadBuildInfo. Empty from a daemon built before the
	// field. Like Checks, it is no table change.
	Version string
	// Disk is whether the node's data-directory disk is encrypted, as
	// nodeinfo.ReadFacts probed it at daemon start. Its Encryption is
	// UNSPECIFIED from a daemon built before the field, and from one that
	// sent a value this build does not know (decodeHeartbeat). Like Version,
	// it is no table change.
	Disk nodeinfo.DiskState
	// Devices are the devices the node's latest read of its host found,
	// none before the first that worked. Like Checks, they are no table
	// change: the placer reads them every membership.Interval.
	Devices []devices.Device
	// Shares are the shares the node's containers use that it can't use
	// now, and those on the node whose folders can't be used as the shares
	// need, and why, in order of ID. Like Checks, they are no table change.
	Shares []ShareProblem
	// Mirrors are how far the node's copies of Cluster folders have come, in
	// order of container, then folder. Like Checks, they are no table
	// change.
	Mirrors []MirrorPosition
	// ServicesSilentFor is how long the node's services haven't answered
	// its daemon: since their last answer, or since it began asking them,
	// if they haven't since; 0 on a node that asks none, a worker. Never
	// negative. Like Checks, it is no table change.
	ServicesSilentFor time.Duration
	// DataLevel is the highest data level the node's build understands
	// (records.DataLevel): 0 from v0.1.0, which reports none.
	DataLevel uint32
}

// ShareProblem is why a node can't use a share now.
type ShareProblem struct {
	Share   string // its ID
	Problem string // in a few words
}

// MirrorPosition is how far a node's copy of a Cluster folder has come: on
// its owner, the node whose copy is in charge, the folder's log; on any
// other node of the container's list, the calls its copy has applied.
type MirrorPosition struct {
	Container, Folder string    // the folder is its path in the container
	Owner             uuid.UUID // the node whose calls the copy holds; uuid.Nil for none
	Generation        uint64    // of those calls
	// LogNumber is of the owner's log the calls are of: 1 for its first of
	// the generation, and one more for each it begins after, as after it
	// stopped unsynced; 0 for none.
	LogNumber uint64
	Applied   uint64 // the sequence of the last call, in that log; 0 for none
	// NotSynced is the copy in charge's alone: no other node of the list
	// is connected, and a sync returns once its own copy alone is synced.
	NotSynced bool
	// Differs is of a copy not open in charge: it differs from its owner's,
	// and waits for a catch-up, or a takeover.
	Differs bool
	// CatchingUp is of a copy not open in charge: it catches up from its
	// owner's by comparison, or a comparison left it partly copied, as a
	// catch-up or an owner's takeover cut off midway, through any restart.
	// It differs, and is incomplete, until one is done: placement passes
	// over it.
	CatchingUp bool
}

// Compare orders p and q, two copies of one Cluster folder, by what each
// holds: a copy that holds no call, of no log, below every copy that holds
// any; then by generation, then by log number, then by applied, as a new
// log's sequence begins again at 1. A copy that differs, which still holds
// the owner's calls up to its applied, as after a restart lost the owner's
// open files, or past it in part, as after a crash, ranks below one that
// doesn't only at the same three. It returns -1 if p is behind q, 1 if it
// is ahead, and 0 if the two are level: a copy is in sync with its owner's,
// which never differs, when they are. It ignores Owner: two owners of one
// generation, as two leaders writing at once could give, are placement's to
// refuse. It is the one order of copies, for placement and for the page.
func (p MirrorPosition) Compare(q MirrorPosition) int {
	return cmp.Or(
		compareBools(p.LogNumber != 0, q.LogNumber != 0),
		cmp.Compare(p.Generation, q.Generation),
		cmp.Compare(p.LogNumber, q.LogNumber),
		cmp.Compare(p.Applied, q.Applied),
		compareBools(!p.Differs, !q.Differs),
	)
}

// compareBools orders false below true.
func compareBools(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

// Status is this node's own status: its Report, which its heartbeats carry,
// and its Priority, which they never do.
type Status struct {
	// Priority is this node's recorded priority, from its own member view:
	// the source the Table reads its peers' priorities from.
	Priority pb.Priority
	Report
}

// rank returns the rank of node id with status s, built by rank.New as the
// Table builds its peers' ranks: ranked is false for a worker (NEVER). The
// error names the field of s that breaks a rule: a priority or tier that
// rank.New refuses, or Eligible without a rank.
func (s Status) rank(id uuid.UUID) (r rank.Rank, ranked bool, err error) {
	r, ranked, err = rank.New(s.Priority, s.Tier, id)
	if err != nil {
		return rank.Rank{}, false, fmt.Errorf("status: %w", err)
	}
	if s.Eligible && !ranked {
		return rank.Rank{}, false, fmt.Errorf("status field eligible: node %s is eligible, but its priority %v has no rank, and only a ranked node can be", id, s.Priority)
	}
	return r, ranked, nil
}

// Heartbeat is one heartbeat: a node's Report, from that node, with the
// sender's wall-clock time, the addresses it knows, and the peers it counts
// skewed.
type Heartbeat struct {
	From uuid.UUID
	Report
	// Wall is the sender's wall-clock time when it sent the heartbeat.
	Wall time.Time
	// Peers are the sender's known addresses, its Table's KnownAddrs.
	Peers []PeerAddr
	// SkewedPeers are the connected peers the sender counts skewed, in order
	// of UUID, from its Table: none is the sender itself. Each node's
	// SkewedPairs hold them.
	SkewedPeers []uuid.UUID
	// ClusterLevel is the cluster's data level as the sender's Table holds
	// it (Table.SetClusterLevel): 0 from v0.1.0, which reports none. The
	// receiver's Runner passes it on (NewRunner).
	ClusterLevel uint32
	// Port is the port the sender's node port listens on. A node that
	// receives a heartbeat on a call in learns the sender's address from it
	// (Runner.ServeHeartbeat).
	Port uint16
}

// check returns an error naming the first field of hb that breaks a rule
// every heartbeat follows.
func (hb Heartbeat) check() error {
	if hb.From == uuid.Nil {
		return errors.New("heartbeat field from: the nil UUID names no node")
	}
	if err := rank.CheckTier(hb.Tier, hb.From); err != nil {
		return fieldError("tier", err)
	}
	if hb.ServicesSilentFor < 0 {
		return fieldError("services_silent_for", fmt.Errorf("%v is negative", hb.ServicesSilentFor))
	}
	return nil
}

// encodeHeartbeat returns the wire form of hb, which must pass check. No
// leader is the empty string. The error names a workload that cannot be
// sent: a state that is no state, or a negative restart count. Both are
// bugs in whatever built the report.
func encodeHeartbeat(hb Heartbeat) (*pb.Heartbeat, error) {
	m := &pb.Heartbeat{
		From:                 hb.From.String(),
		Tier:                 uint32(hb.Tier),
		Eligible:             hb.Eligible,
		Wall:                 timestamppb.New(hb.Wall),
		Usage:                encodeUsage(hb.Usage),
		Resyncing:            hb.Resyncing,
		Port:                 uint32(hb.Port),
		Version:              hb.Version,
		DiskEncryption:       hb.Disk.Encryption,
		DiskEncryptionReason: hb.Disk.Reason,
		DataLevel:            hb.DataLevel,
		ClusterLevel:         hb.ClusterLevel,
	}
	if hb.Leader != uuid.Nil {
		m.Leader = hb.Leader.String()
	}
	for _, p := range hb.Peers {
		m.Peers = append(m.Peers, &pb.PeerAddr{Id: p.ID.String(), Addr: p.Addr})
	}
	for _, id := range hb.SkewedPeers {
		m.SkewedPeers = append(m.SkewedPeers, id.String())
	}
	for _, c := range hb.Checks {
		m.Checks = append(m.Checks, &pb.HeartbeatCheck{Name: c.Name, Ok: c.OK, Found: c.Found, Fix: c.Fix, Note: c.Note, Containers: c.Containers, Contained: c.Contained})
	}
	for i, w := range hb.Workloads {
		wm, err := encodeWorkload(w)
		if err != nil {
			return nil, fieldError(fmt.Sprintf("workloads[%d]", i), err)
		}
		m.Workloads = append(m.Workloads, wm)
	}
	for _, d := range hb.Devices {
		m.Devices = append(m.Devices, devices.DeviceToProto(d))
	}
	for _, sh := range hb.Shares {
		m.Shares = append(m.Shares, &pb.HeartbeatShare{ShareId: sh.Share, Problem: sh.Problem})
	}
	for _, p := range hb.Mirrors {
		mp := &pb.HeartbeatMirror{
			Container: p.Container, Folder: p.Folder, Generation: p.Generation, LogNumber: p.LogNumber, Applied: p.Applied,
			NotSynced: p.NotSynced, Differs: p.Differs, CatchingUp: p.CatchingUp,
		}
		if p.Owner != uuid.Nil {
			mp.OwnerId = p.Owner.String()
		}
		m.Mirrors = append(m.Mirrors, mp)
	}
	if hb.ServicesSilentFor != 0 {
		m.ServicesSilentFor = durationpb.New(hb.ServicesSilentFor)
	}
	return m, nil
}

func encodeWorkload(w workload.Status) (*pb.HeartbeatWorkload, error) {
	state, err := EncodeWorkloadState(w.State)
	if err != nil {
		return nil, err
	}
	if w.Restarts < 0 {
		return nil, fmt.Errorf("restarts %d is negative", w.Restarts)
	}
	if int64(w.Restarts) > math.MaxUint32 {
		return nil, fmt.Errorf("restarts %d does not fit the wire", w.Restarts)
	}
	var web []*pb.HeartbeatWeb
	for _, p := range w.Web {
		web = append(web, &pb.HeartbeatWeb{Port: uint32(p.Port), Https: p.HTTPS, Path: p.Path})
	}
	return &pb.HeartbeatWorkload{
		Web:          web,
		Name:         w.Name,
		State:        state,
		Detail:       w.Detail,
		RunningSince: encodeOptionalTime(w.RunningSince),
		Restarts:     uint32(w.Restarts),
		NextStart:    encodeOptionalTime(w.NextStart),
	}, nil
}

// EncodeWorkloadState returns s, a state a node reports, as the state of the
// wire and of the public API. A state that is not one a node reports is an
// error.
func EncodeWorkloadState(s workload.State) (pb.WorkloadState, error) {
	switch s {
	case workload.StateRunning:
		return pb.WorkloadState_WORKLOAD_STATE_RUNNING, nil
	case workload.StateStarting:
		return pb.WorkloadState_WORKLOAD_STATE_STARTING, nil
	case workload.StateStopped:
		return pb.WorkloadState_WORKLOAD_STATE_STOPPED, nil
	case workload.StateFailed:
		return pb.WorkloadState_WORKLOAD_STATE_FAILED, nil
	case workload.StateBlocked:
		return pb.WorkloadState_WORKLOAD_STATE_BLOCKED, nil
	}
	return pb.WorkloadState_WORKLOAD_STATE_UNSPECIFIED, fmt.Errorf("state %v is not one a node reports", s)
}

// encodeOptionalTime is the timestamp of t, or nil, which is unset, for the
// zero time.
func encodeOptionalTime(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func encodeUsage(s nodeinfo.Sample) *pb.Usage {
	m := &pb.Usage{
		At:         timestamppb.New(s.At),
		CpuPercent: s.CPUPercent,
		MemUsed:    s.MemUsed,
		Gpu:        &pb.GPUUsage{Available: s.GPU.Available, Percent: s.GPU.Percent, MemUsed: s.GPU.MemUsed},

		MemCache:         s.MemCache,
		MemZfsCache:      s.MemZFSCache,
		CpuCelsius:       s.Sensors.CPUCelsius,
		GpuCelsius:       s.Sensors.GPUCelsius,
		FanRpm:           s.Sensors.FanRPM,
		PoolsUnavailable: s.PoolsUnavailable,
	}
	for _, d := range s.Sensors.Drives {
		m.Drives = append(m.Drives, &pb.HeartbeatDrive{Name: d.Name, Celsius: d.Celsius})
	}
	for _, p := range s.Pools {
		m.Pools = append(m.Pools, &pb.HeartbeatPool{Name: p.Name, Size: p.Size, Allocated: p.Allocated, Health: p.Health})
	}
	for _, d := range s.Disks {
		details := s.DiskDetails[d.Mount]
		m.Disks = append(m.Disks, &pb.DiskUsage{Mount: d.Mount, Available: d.Available, Used: d.Used, Total: d.Total, Free: details.Free, ZfsPool: details.Pool})
	}
	return m
}

// unknownValue is a value of an enum that a heartbeat carried, and that this
// build does not know: one added since, which a newer node reports. It names
// what carried the value, and the value's number on the wire, as in
// "container web in state 9" or "disk encryption 9".
type unknownValue string

// decodeHeartbeat returns the heartbeat that m carries, or an error that names
// a field that is missing or malformed. The result passes check, which
// refuses a tier outside 1 to 4. A value this build does not know is no
// error, and unknown holds it: a container's status in such a state, which
// the heartbeat goes without, so the container shows as no report from the
// sender; a disk encryption, which the heartbeat goes without too, so the
// sender's disk shows as not reported, as from a daemon built before the
// field; and a device's kind, which the heartbeat goes without the device
// for.
func decodeHeartbeat(m *pb.Heartbeat) (hb Heartbeat, unknown []unknownValue, err error) {
	if m == nil {
		return Heartbeat{}, nil, errors.New("heartbeat: missing")
	}
	from, err := ca.ParseNodeID(m.GetFrom())
	if err != nil {
		return Heartbeat{}, nil, fieldError("from", err)
	}
	hb = Heartbeat{From: from, ClusterLevel: m.GetClusterLevel(), Report: Report{Tier: int(m.GetTier()), Eligible: m.GetEligible(), Resyncing: m.GetResyncing(), Version: m.GetVersion(), DataLevel: m.GetDataLevel()}}
	if _, ok := pb.DiskEncryption_name[int32(m.GetDiskEncryption())]; ok {
		hb.Disk = nodeinfo.DiskState{Encryption: m.GetDiskEncryption(), Reason: m.GetDiskEncryptionReason()}
	} else {
		unknown = append(unknown, unknownValue(fmt.Sprintf("disk encryption %d", m.GetDiskEncryption())))
	}
	if l := m.GetLeader(); l != "" {
		if hb.Leader, err = ca.ParseNodeID(l); err != nil {
			return Heartbeat{}, nil, fieldError("leader", err)
		}
	}
	if m.GetPort() == 0 || m.GetPort() > 65535 {
		return Heartbeat{}, nil, fieldError("port", fmt.Errorf("%d is not a port", m.GetPort()))
	}
	hb.Port = uint16(m.GetPort())
	if hb.Wall, err = decodeTime(m.GetWall()); err != nil {
		return Heartbeat{}, nil, fieldError("wall", err)
	}
	if hb.Usage, err = decodeUsage(m.GetUsage()); err != nil {
		return Heartbeat{}, nil, err
	}
	for i, p := range m.GetPeers() {
		id, err := ca.ParseNodeID(p.GetId())
		if err != nil {
			return Heartbeat{}, nil, fieldError(fmt.Sprintf("peers[%d].id", i), err)
		}
		addr, err := transport.ParseNodeAddr(p.GetAddr())
		if err != nil {
			return Heartbeat{}, nil, fieldError(fmt.Sprintf("peers[%d].addr", i), err)
		}
		hb.Peers = append(hb.Peers, PeerAddr{ID: id, Addr: addr})
	}
	for i, s := range m.GetSkewedPeers() {
		field := fmt.Sprintf("skewed_peers[%d]", i)
		id, err := ca.ParseNodeID(s)
		if err != nil {
			return Heartbeat{}, nil, fieldError(field, err)
		}
		if id == from {
			return Heartbeat{}, nil, fieldError(field, fmt.Errorf("node %s is the sender, which is never skewed against itself", id))
		}
		hb.SkewedPeers = append(hb.SkewedPeers, id)
	}
	for i, c := range m.GetChecks() {
		check, err := decodeCheck(c, fmt.Sprintf("checks[%d]", i))
		if err != nil {
			return Heartbeat{}, nil, err
		}
		hb.Checks = append(hb.Checks, check)
	}
	for i, w := range m.GetWorkloads() {
		ws, known, err := decodeWorkload(w, fmt.Sprintf("workloads[%d]", i))
		switch {
		case err != nil:
			return Heartbeat{}, nil, err
		case !known:
			unknown = append(unknown, unknownValue(fmt.Sprintf("container %s in state %d", w.GetName(), w.GetState())))
		default:
			hb.Workloads = append(hb.Workloads, ws)
		}
	}
	for i, d := range m.GetDevices() {
		if _, known := pb.DeviceKind_name[int32(d.GetKind())]; !known {
			unknown = append(unknown, unknownValue(fmt.Sprintf("device %s of kind %d", d.GetPath(), d.GetKind())))
			continue
		}
		device, err := devices.DeviceFromProto(d)
		if err != nil {
			return Heartbeat{}, nil, fieldError(fmt.Sprintf("devices[%d]", i), err)
		}
		hb.Devices = append(hb.Devices, device)
	}
	for i, sh := range m.GetShares() {
		switch {
		case sh.GetShareId() == "":
			return Heartbeat{}, nil, fieldError(fmt.Sprintf("shares[%d].share_id", i), errors.New("empty"))
		case sh.GetProblem() == "":
			return Heartbeat{}, nil, fieldError(fmt.Sprintf("shares[%d].problem", i), errors.New("empty"))
		}
		hb.Shares = append(hb.Shares, ShareProblem{Share: sh.GetShareId(), Problem: sh.GetProblem()})
	}
	if hb.Mirrors, err = DecodeMirrors(m.GetMirrors()); err != nil {
		return Heartbeat{}, nil, err
	}
	if d := m.GetServicesSilentFor(); d != nil {
		if err := d.CheckValid(); err != nil {
			return Heartbeat{}, nil, fieldError("services_silent_for", err)
		}
		hb.ServicesSilentFor = d.AsDuration()
	}
	if err := hb.check(); err != nil {
		return Heartbeat{}, nil, err
	}
	return hb, unknown, nil
}

// DecodeMirrors returns the positions ms carry, as a heartbeat's mirrors
// field holds them, and as the services' Status answers them: each names
// its container and folder, and its owner, if any, by its ID.
func DecodeMirrors(ms []*pb.HeartbeatMirror) ([]MirrorPosition, error) {
	var out []MirrorPosition
	for i, p := range ms {
		switch {
		case p.GetContainer() == "":
			return nil, fieldError(fmt.Sprintf("mirrors[%d].container", i), errors.New("empty"))
		case p.GetFolder() == "":
			return nil, fieldError(fmt.Sprintf("mirrors[%d].folder", i), errors.New("empty"))
		}
		var owner uuid.UUID
		if id := p.GetOwnerId(); id != "" {
			var err error
			if owner, err = uuid.Parse(id); err != nil {
				return nil, fieldError(fmt.Sprintf("mirrors[%d].owner_id", i), err)
			}
		}
		out = append(out, MirrorPosition{
			Container: p.GetContainer(), Folder: p.GetFolder(), Owner: owner, Generation: p.GetGeneration(), LogNumber: p.GetLogNumber(),
			Applied: p.GetApplied(), NotSynced: p.GetNotSynced(), Differs: p.GetDiffers(), CatchingUp: p.GetCatchingUp(),
		})
	}
	return out, nil
}

// decodeCheck returns the Doctor check that m carries, which the heartbeat
// field named field holds.
func decodeCheck(m *pb.HeartbeatCheck, field string) (doctor.Check, error) {
	if m.GetName() == "" {
		return doctor.Check{}, fieldError(field+".name", errors.New("empty"))
	}
	return doctor.Check{Name: m.GetName(), OK: m.GetOk(), Found: m.GetFound(), Fix: m.GetFix(), Note: m.GetNote(), Containers: m.GetContainers(), Contained: m.GetContained()}, nil
}

// decodeWorkload returns the status that m carries, which the heartbeat
// field named field holds. A state this build does not know, one added
// since, is no error: known is false, and the status is to be skipped.
func decodeWorkload(m *pb.HeartbeatWorkload, field string) (ws workload.Status, known bool, err error) {
	if m.GetName() == "" {
		return workload.Status{}, false, fieldError(field+".name", errors.New("empty"))
	}
	if _, ok := pb.WorkloadState_name[int32(m.GetState())]; !ok {
		return workload.Status{}, false, nil
	}
	state, err := decodeWorkloadState(m.GetState())
	if err != nil {
		return workload.Status{}, false, fieldError(field+".state", err)
	}
	ws = workload.Status{Name: m.GetName(), State: state, Detail: m.GetDetail(), Restarts: int(m.GetRestarts())}
	if ws.RunningSince, err = decodeOptionalTime(m.GetRunningSince()); err != nil {
		return workload.Status{}, false, fieldError(field+".running_since", err)
	}
	if ws.NextStart, err = decodeOptionalTime(m.GetNextStart()); err != nil {
		return workload.Status{}, false, fieldError(field+".next_start", err)
	}
	for i, p := range m.GetWeb() {
		if p.GetPort() == 0 || p.GetPort() > math.MaxUint16 || !strings.HasPrefix(p.GetPath(), "/") {
			return workload.Status{}, false, fieldError(fmt.Sprintf("%s.web[%d]", field, i), errors.New("not a port and a path"))
		}
		ws.Web = append(ws.Web, workload.WebPage{Port: uint16(p.GetPort()), HTTPS: p.GetHttps(), Path: p.GetPath()})
	}
	return ws, true, nil
}

// decodeWorkloadState returns s, a state this build knows, as a node reports
// it, and refuses the states that no node reports: UNSPECIFIED, and those
// for public views only.
func decodeWorkloadState(s pb.WorkloadState) (workload.State, error) {
	switch s {
	case pb.WorkloadState_WORKLOAD_STATE_RUNNING:
		return workload.StateRunning, nil
	case pb.WorkloadState_WORKLOAD_STATE_STARTING:
		return workload.StateStarting, nil
	case pb.WorkloadState_WORKLOAD_STATE_STOPPED:
		return workload.StateStopped, nil
	case pb.WorkloadState_WORKLOAD_STATE_FAILED:
		return workload.StateFailed, nil
	case pb.WorkloadState_WORKLOAD_STATE_BLOCKED:
		return workload.StateBlocked, nil
	}
	return 0, fmt.Errorf("%v is not a state a node reports", s)
}

func decodeUsage(m *pb.Usage) (nodeinfo.Sample, error) {
	if m == nil {
		return nodeinfo.Sample{}, fieldError("usage", errors.New("missing"))
	}
	at, err := decodeTime(m.GetAt())
	if err != nil {
		return nodeinfo.Sample{}, fieldError("usage.at", err)
	}
	gpu := m.GetGpu()
	if gpu == nil {
		return nodeinfo.Sample{}, fieldError("usage.gpu", errors.New("missing"))
	}
	s := nodeinfo.Sample{
		Usage: nodeinfo.Usage{
			At:         at,
			CPUPercent: m.GetCpuPercent(),
			MemUsed:    m.GetMemUsed(),
			GPU:        nodeinfo.GPUUsage{Available: gpu.GetAvailable(), Percent: gpu.GetPercent(), MemUsed: gpu.MemUsed},
		},
		Details: nodeinfo.Details{
			MemCache:    m.MemCache,
			MemZFSCache: m.MemZfsCache,
			Sensors: nodeinfo.Sensors{
				CPUCelsius: m.CpuCelsius,
				GPUCelsius: m.GpuCelsius,
				FanRPM:     m.GetFanRpm(),
			},
			PoolsUnavailable: m.GetPoolsUnavailable(),
			DiskDetails:      make(map[string]nodeinfo.DiskDetails, len(m.GetDisks())),
		},
	}
	for _, d := range m.GetDrives() {
		s.Sensors.Drives = append(s.Sensors.Drives, nodeinfo.DriveTemperature{Name: d.GetName(), Celsius: d.GetCelsius()})
	}
	for _, p := range m.GetPools() {
		s.Pools = append(s.Pools, nodeinfo.Pool{Name: p.GetName(), Size: p.Size, Allocated: p.Allocated, Health: p.GetHealth()})
	}
	for _, d := range m.GetDisks() {
		s.Disks = append(s.Disks, nodeinfo.DiskUsage{Mount: d.GetMount(), Available: d.GetAvailable(), Used: d.GetUsed(), Total: d.GetTotal()})
		s.DiskDetails[d.GetMount()] = nodeinfo.DiskDetails{Free: d.Free, Pool: d.GetZfsPool()}
	}
	return s, nil
}

func decodeTime(ts *timestamppb.Timestamp) (time.Time, error) {
	if ts == nil {
		return time.Time{}, errors.New("missing")
	}
	if err := ts.CheckValid(); err != nil {
		return time.Time{}, err
	}
	return ts.AsTime(), nil
}

// decodeOptionalTime is the time ts holds, or the zero time for an unset ts.
func decodeOptionalTime(ts *timestamppb.Timestamp) (time.Time, error) {
	if ts == nil {
		return time.Time{}, nil
	}
	return decodeTime(ts)
}

// fieldError is a decoding error for the named field.
func fieldError(field string, err error) error {
	return fmt.Errorf("heartbeat field %s: %w", field, err)
}
