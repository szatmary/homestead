// Package membership tracks which peers this node is connected to, by
// heartbeats, and chooses the leader (spec section 12). Each node sends every
// peer whose address it knows a heartbeat every Interval; a peer heard from
// within DownAfter, in either direction, is connected. A peer whose wall
// clock differs from this node's by more than SkewLimit, or that says it is
// resyncing, is skewed, and counts for nothing in leader choice. Each
// heartbeat reports the peers its sender counts skewed, so every node knows
// every skewed pair, its own and its peers' (spec section 12, "Visibility").
// A peer's rank comes from the priority that this node's own member view
// records for it, never from the peer itself. The leader is the
// lowest-ranked eligible node among this node and its connected, non-skewed
// peers.
package membership

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/rank"
	"github.com/szatmary/homestead/internal/transport"
)

const (
	// Interval is how often a node sends each peer a heartbeat.
	Interval = 2 * time.Second
	// DownAfter is how long a peer may go unheard before it is down.
	DownAfter = 10 * time.Second
	// SkewLimit is how far a peer's wall clock may be from this node's
	// before the pair is skewed.
	SkewLimit = 10 * time.Minute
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
	Usage nodeinfo.Usage
	// Resyncing says the node's own latest stamp is more than SkewLimit
	// ahead of its wall clock, and it is re-syncing its store (spec section
	// 12, "A clock that was ahead"). Its peers treat it as skewed until a
	// heartbeat no longer says so.
	Resyncing bool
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
	return nil
}

// encodeHeartbeat returns the wire form of hb, which must pass check. No
// leader is the empty string.
func encodeHeartbeat(hb Heartbeat) *pb.Heartbeat {
	m := &pb.Heartbeat{
		From:      hb.From.String(),
		Tier:      uint32(hb.Tier),
		Eligible:  hb.Eligible,
		Wall:      timestamppb.New(hb.Wall),
		Usage:     encodeUsage(hb.Usage),
		Resyncing: hb.Resyncing,
		Port:      uint32(hb.Port),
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
	return m
}

func encodeUsage(u nodeinfo.Usage) *pb.Usage {
	m := &pb.Usage{
		At:         timestamppb.New(u.At),
		CpuPercent: u.CPUPercent,
		MemUsed:    u.MemUsed,
		Gpu:        &pb.GPUUsage{Available: u.GPU.Available, Percent: u.GPU.Percent, MemUsed: u.GPU.MemUsed},
	}
	for _, d := range u.Disks {
		m.Disks = append(m.Disks, &pb.DiskUsage{Mount: d.Mount, Available: d.Available, Used: d.Used, Total: d.Total})
	}
	return m
}

// decodeHeartbeat returns the heartbeat that m carries, or an error that names
// a field that is missing or malformed. The result passes check, which
// refuses a tier outside 1 to 4.
func decodeHeartbeat(m *pb.Heartbeat) (Heartbeat, error) {
	if m == nil {
		return Heartbeat{}, errors.New("heartbeat: missing")
	}
	from, err := ca.ParseNodeID(m.GetFrom())
	if err != nil {
		return Heartbeat{}, fieldError("from", err)
	}
	hb := Heartbeat{From: from, Report: Report{Tier: int(m.GetTier()), Eligible: m.GetEligible(), Resyncing: m.GetResyncing()}}
	if l := m.GetLeader(); l != "" {
		if hb.Leader, err = ca.ParseNodeID(l); err != nil {
			return Heartbeat{}, fieldError("leader", err)
		}
	}
	if m.GetPort() == 0 || m.GetPort() > 65535 {
		return Heartbeat{}, fieldError("port", fmt.Errorf("%d is not a port", m.GetPort()))
	}
	hb.Port = uint16(m.GetPort())
	if hb.Wall, err = decodeTime(m.GetWall()); err != nil {
		return Heartbeat{}, fieldError("wall", err)
	}
	if hb.Usage, err = decodeUsage(m.GetUsage()); err != nil {
		return Heartbeat{}, err
	}
	for i, p := range m.GetPeers() {
		id, err := ca.ParseNodeID(p.GetId())
		if err != nil {
			return Heartbeat{}, fieldError(fmt.Sprintf("peers[%d].id", i), err)
		}
		addr, err := transport.ParseNodeAddr(p.GetAddr())
		if err != nil {
			return Heartbeat{}, fieldError(fmt.Sprintf("peers[%d].addr", i), err)
		}
		hb.Peers = append(hb.Peers, PeerAddr{ID: id, Addr: addr})
	}
	for i, s := range m.GetSkewedPeers() {
		field := fmt.Sprintf("skewed_peers[%d]", i)
		id, err := ca.ParseNodeID(s)
		if err != nil {
			return Heartbeat{}, fieldError(field, err)
		}
		if id == from {
			return Heartbeat{}, fieldError(field, fmt.Errorf("node %s is the sender, which is never skewed against itself", id))
		}
		hb.SkewedPeers = append(hb.SkewedPeers, id)
	}
	if err := hb.check(); err != nil {
		return Heartbeat{}, err
	}
	return hb, nil
}

func decodeUsage(m *pb.Usage) (nodeinfo.Usage, error) {
	if m == nil {
		return nodeinfo.Usage{}, fieldError("usage", errors.New("missing"))
	}
	at, err := decodeTime(m.GetAt())
	if err != nil {
		return nodeinfo.Usage{}, fieldError("usage.at", err)
	}
	gpu := m.GetGpu()
	if gpu == nil {
		return nodeinfo.Usage{}, fieldError("usage.gpu", errors.New("missing"))
	}
	u := nodeinfo.Usage{
		At:         at,
		CPUPercent: m.GetCpuPercent(),
		MemUsed:    m.GetMemUsed(),
		GPU:        nodeinfo.GPUUsage{Available: gpu.GetAvailable(), Percent: gpu.GetPercent(), MemUsed: gpu.GetMemUsed()},
	}
	for _, d := range m.GetDisks() {
		u.Disks = append(u.Disks, nodeinfo.DiskUsage{Mount: d.GetMount(), Available: d.GetAvailable(), Used: d.GetUsed(), Total: d.GetTotal()})
	}
	return u, nil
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

// fieldError is a decoding error for the named field.
func fieldError(field string, err error) error {
	return fmt.Errorf("heartbeat field %s: %w", field, err)
}
