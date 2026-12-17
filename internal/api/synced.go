package api

import (
	"slices"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
)

// copySight is what the nodes say of their copies of Synced folders at one
// moment: this node's own positions and each peer's from its latest
// heartbeat, up or not, and which nodes are up.
type copySight struct {
	up      map[uuid.UUID]bool                        // the nodes whose copies serve now (servesCopies)
	heard   map[uuid.UUID][]membership.MirrorPosition // by node: each copy's position, as it last reported them
	charges map[string]records.Synced                 // the synced record of each container that has one, by name
}

// newCopySight returns what s's node sees of the copies of every node in
// nodes now.
func (s workloadsService) newCopySight(nodes []*pb.NodeRecord) (copySight, error) {
	all, err := records.SyncedAll(s.node.Store())
	if err != nil {
		return copySight{}, err
	}
	self, table, now := s.node.ID(), s.node.Table(), s.node.Clock().Now()
	report := s.node.SelfReport()
	sight := copySight{
		up:      map[uuid.UUID]bool{self: servesCopies(report.ServicesSilentFor)},
		heard:   map[uuid.UUID][]membership.MirrorPosition{self: report.Mirrors},
		charges: map[string]records.Synced{},
	}
	for _, p := range table.Connected() {
		sight.up[p.From] = servesCopies(p.ServicesSilent(now))
	}
	for _, rec := range nodes {
		// records.Nodes checked that the id is a UUID in canonical form.
		id := uuid.MustParse(rec.GetId())
		if p, heard := table.Peer(id); heard && id != self {
			sight.heard[id] = p.Mirrors
		}
	}
	for _, r := range all {
		sight.charges[r.Name] = r
	}
	return sight, nil
}

// servesCopies reports whether a connected node whose services have gone
// silent for silent serves its copies: not once they have been silent for
// membership.DownAfter, as the daemon counts a silence (its
// servicesSilent), for silent services serve nothing.
func servesCopies(silent time.Duration) bool { return silent < membership.DownAfter }

// copiesOf returns each node's copy of each Synced folder of the container
// called name, whose fields are fields, as the API reports them: folder by
// folder, in the order of its Synced= lines, and for each, the
// leader-eligible nodes, APPROVED, with a priority other than NEVER, whose
// services keep a copy of every Synced folder, wherever the container
// runs, ordered as the Nodes list is (nodeOrder). nodes holds every node
// record by id.
//
// Each copy is judged against the copy in charge, as its node last
// reported it, and against the generation of the synced record
// (yardstick.state). With no copy in charge yet, or no report of it, it is
// judged against the furthest copy the nodes report: the one the leader
// would put in charge.
func (c copySight) copiesOf(name string, fields *pb.WorkloadFields, nodes map[string]*pb.NodeRecord) []*pb.SyncedCopy {
	if len(fields.GetSynced()) == 0 {
		return nil
	}
	charge, inCharge := c.charges[name]
	var holders []*pb.NodeRecord
	for _, rec := range nodes {
		if records.IsReplicator(rec) {
			holders = append(holders, rec)
		}
	}
	slices.SortFunc(holders, func(a, b *pb.NodeRecord) int {
		return nodeOrder(a.GetName(), a.GetId(), b.GetName(), b.GetId())
	})

	var out []*pb.SyncedCopy
	for _, folder := range fields.GetSynced() {
		judge := yardstick{}
		ok := false
		if inCharge {
			judge.owner, judge.generation = charge.Owner, charge.Generation
			judge.reference, ok = c.position(charge.Owner, name, folder)
		}
		if !ok {
			judge.reference = c.furthest(holders, name, folder)
		}
		for _, rec := range holders {
			id := uuid.MustParse(rec.GetId())
			p, _ := c.position(id, name, folder)
			out = append(out, &pb.SyncedCopy{
				NodeId:   rec.GetId(),
				NodeName: rec.GetName(),
				Folder:   folder,
				State:    judge.state(id, c.up[id], p),
			})
		}
	}
	return out
}

// position returns node's copy of the container's Synced folder, as node
// last reported it; ok is false if it reported none. A node that holds no
// copy holds no call, as the zero position does.
func (c copySight) position(node uuid.UUID, container, folder string) (membership.MirrorPosition, bool) {
	i := slices.IndexFunc(c.heard[node], func(p membership.MirrorPosition) bool {
		return p.Container == container && p.Folder == folder
	})
	if i < 0 {
		return membership.MirrorPosition{}, false
	}
	return c.heard[node][i], true
}

// furthest returns the furthest copy of the container's Synced folder that
// nodes report (membership.MirrorPosition.Compare): the zero position, which
// holds no call, if none reports one.
func (c copySight) furthest(nodes []*pb.NodeRecord, container, folder string) membership.MirrorPosition {
	var best membership.MirrorPosition
	for _, rec := range nodes {
		if p, ok := c.position(uuid.MustParse(rec.GetId()), container, folder); ok && p.Compare(best) > 0 {
			best = p
		}
	}
	return best
}

// yardstick is what every node's copy of one Synced folder is judged by.
type yardstick struct {
	reference  membership.MirrorPosition // the copy each is judged against
	owner      uuid.UUID                 // the node of the copy in charge, as the synced record names it; uuid.Nil with no record
	generation uint64                    // the synced record's generation, from 1; 0 with no record
}

// state returns how p, node's copy, stands: down when node isn't up (not
// connected, or its services silent); catching up when the copy differs or
// is partly copied, as only
// a copy not in charge can be, or holds calls of a later generation than
// the record's, which a catch-up from the copy in charge throws away; for
// the copy in charge, not synced when it says so, and in sync otherwise;
// for any other, behind when it holds fewer calls than the reference, and
// in sync otherwise.
//
// A copy ahead of the reference holds every call the reference does. The
// nodes report at different moments, so a copy that took the calls of the
// copy in charge since its last report is ahead of it; and in a takeover
// the copy the copy in charge catches up from is ahead of it.
func (y yardstick) state(node uuid.UUID, up bool, p membership.MirrorPosition) pb.SyncedState {
	isOwner := y.owner != uuid.Nil && node == y.owner
	switch {
	case !up:
		return pb.SyncedState_SYNCED_STATE_DOWN
	case p.CatchingUp || p.Differs, y.generation > 0 && p.Generation > y.generation:
		return pb.SyncedState_SYNCED_STATE_CATCHING_UP
	case isOwner && p.NotSynced:
		return pb.SyncedState_SYNCED_STATE_NOT_SYNCED
	case !isOwner && p.Compare(y.reference) < 0:
		return pb.SyncedState_SYNCED_STATE_BEHIND
	}
	return pb.SyncedState_SYNCED_STATE_IN_SYNC
}
