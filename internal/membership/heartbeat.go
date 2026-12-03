// Package membership tracks which peers this node is connected to, by
// heartbeats, and chooses the leader (spec section 12). Each node sends every
// peer whose address it knows a heartbeat every Interval; a peer heard from
// within DownAfter, in either direction, is connected. A peer whose wall clock
// differs from this node's by more than SkewLimit, or that says it is
// resyncing, is skewed, and counts for nothing in leader choice. The leader is the lowest-ranked eligible node
// among this node and its connected, non-skewed peers.
package membership

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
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

// Status is what a node says about itself in its heartbeats.
type Status struct {
	// Rank is the node's rank when Ranked, and the zero Rank otherwise, as
	// rank.New gives them.
	Rank   rank.Rank
	Ranked bool
	// Eligible says the node may lead now. Only a ranked node can be.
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

// Heartbeat is one heartbeat: a node's Status, from that node, with the
// sender's wall-clock time and the addresses it knows.
type Heartbeat struct {
	From uuid.UUID
	Status
	// Wall is the sender's wall-clock time when it sent the heartbeat.
	Wall time.Time
	// Peers are the sender's known addresses, its Table's KnownAddrs.
	Peers []PeerAddr
}

// check returns an error naming the first field of hb that breaks a rule
// every heartbeat follows.
func (hb Heartbeat) check() error {
	if hb.From == uuid.Nil {
		return errors.New("heartbeat field from: the nil UUID names no node")
	}
	return hb.Status.check(hb.From)
}

// check returns an error naming the first field of s that breaks a rule
// for the status of node id.
func (s Status) check(id uuid.UUID) error {
	switch {
	case s.Ranked && s.Rank.ID != id:
		return fmt.Errorf("heartbeat field rank: it is the rank of node %s, not of node %s", s.Rank.ID, id)
	case !s.Ranked && s.Rank != (rank.Rank{}):
		return fmt.Errorf("heartbeat field rank: node %s has no rank but carries %+v", id, s.Rank)
	case s.Eligible && !s.Ranked:
		return fmt.Errorf("heartbeat field eligible: node %s says it is eligible, but only a ranked node can be", id)
	}
	return nil
}

// encodeHeartbeat returns the wire form of hb, which must pass check. A
// worker sends no rank, and no leader is the empty string.
func encodeHeartbeat(hb Heartbeat) *pb.Heartbeat {
	m := &pb.Heartbeat{
		From:      hb.From.String(),
		Eligible:  hb.Eligible,
		Wall:      timestamppb.New(hb.Wall),
		Usage:     encodeUsage(hb.Usage),
		Resyncing: hb.Resyncing,
	}
	if hb.Ranked {
		m.Rank = &pb.Rank{Priority: hb.Rank.UserPriority(), Tier: uint32(hb.Rank.Tier)}
	}
	if hb.Leader != uuid.Nil {
		m.Leader = hb.Leader.String()
	}
	for _, p := range hb.Peers {
		m.Peers = append(m.Peers, &pb.PeerAddr{Id: p.ID.String(), Addr: p.Addr})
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
		m.Disks = append(m.Disks, &pb.DiskUsage{Mount: d.Mount, Used: d.Used, Total: d.Total})
	}
	return m
}

// decodeHeartbeat returns the heartbeat that m carries, or an error that names
// the first field that is missing or malformed. The rank is rebuilt with
// rank.New, so Rank and Ranked cannot disagree, and the result passes check.
func decodeHeartbeat(m *pb.Heartbeat) (Heartbeat, error) {
	if m == nil {
		return Heartbeat{}, errors.New("heartbeat: missing")
	}
	from, err := parseNodeID(m.GetFrom())
	if err != nil {
		return Heartbeat{}, fieldError("from", err)
	}
	hb := Heartbeat{From: from, Status: Status{Eligible: m.GetEligible(), Resyncing: m.GetResyncing()}}
	if r := m.GetRank(); r != nil {
		hb.Rank, hb.Ranked, err = rank.New(r.GetPriority(), int(r.GetTier()), from)
		if err != nil {
			return Heartbeat{}, fieldError("rank", err)
		}
		if !hb.Ranked {
			return Heartbeat{}, fieldError("rank", fmt.Errorf("priority %v has no rank: a worker sends no rank", r.GetPriority()))
		}
	}
	if l := m.GetLeader(); l != "" {
		if hb.Leader, err = parseNodeID(l); err != nil {
			return Heartbeat{}, fieldError("leader", err)
		}
	}
	if hb.Wall, err = decodeTime(m.GetWall()); err != nil {
		return Heartbeat{}, fieldError("wall", err)
	}
	if hb.Usage, err = decodeUsage(m.GetUsage()); err != nil {
		return Heartbeat{}, err
	}
	for i, p := range m.GetPeers() {
		id, err := parseNodeID(p.GetId())
		if err != nil {
			return Heartbeat{}, fieldError(fmt.Sprintf("peers[%d].id", i), err)
		}
		addr, err := transport.ParseNodeAddr(p.GetAddr())
		if err != nil {
			return Heartbeat{}, fieldError(fmt.Sprintf("peers[%d].addr", i), err)
		}
		hb.Peers = append(hb.Peers, PeerAddr{ID: id, Addr: addr})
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
		u.Disks = append(u.Disks, nodeinfo.DiskUsage{Mount: d.GetMount(), Used: d.GetUsed(), Total: d.GetTotal()})
	}
	return u, nil
}

// parseNodeID parses a node's UUID in canonical text form, as records hold
// it. The nil UUID names no node.
func parseNodeID(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, fmt.Errorf("%q is not a UUID: %w", s, err)
	}
	if id.String() != s {
		return uuid.Nil, fmt.Errorf("%q is not a UUID in canonical form, %s", s, id)
	}
	if id == uuid.Nil {
		return uuid.Nil, errors.New("the nil UUID names no node")
	}
	return id, nil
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
