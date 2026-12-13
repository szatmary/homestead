package api

import (
	"slices"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
)

// copySight is what the nodes say of their copies of Synced folders at one
// moment: this node's own positions and each peer's from its latest
// heartbeat, connected or not, and which nodes are connected.
type copySight struct {
	connected map[uuid.UUID]bool                        // this node, and the peers connected now
	heard     map[uuid.UUID][]membership.MirrorPosition // by node: each copy's position, as it last reported them
	owners    map[string]records.Synced                 // the synced record of each container that has one, by name
}

// newCopySight returns what s's node sees of the copies of every node in
// nodes now.
func (s workloadsService) newCopySight(nodes []*pb.NodeRecord) (copySight, error) {
	all, err := records.SyncedAll(s.node.Store())
	if err != nil {
		return copySight{}, err
	}
	self, table := s.node.ID(), s.node.Table()
	sight := copySight{
		connected: map[uuid.UUID]bool{self: true},
		heard:     map[uuid.UUID][]membership.MirrorPosition{self: s.node.SelfReport().Mirrors},
		owners:    map[string]records.Synced{},
	}
	for _, p := range table.Connected() {
		sight.connected[p.From] = true
	}
	for _, rec := range nodes {
		// records.Nodes checked that the id is a UUID in canonical form.
		id := uuid.MustParse(rec.GetId())
		if p, heard := table.Peer(id); heard && id != self {
			sight.heard[id] = p.Mirrors
		}
	}
	for _, r := range all {
		sight.owners[r.Name] = r
	}
	return sight, nil
}

// copiesOf returns each node's copy of each Synced folder of the container
// called name, whose fields are fields, as the API reports them: folder by
// folder, in the order of its Synced= lines, and for each, the APPROVED
// nodes of its list, with its owner, the node it runs on, if the list no
// longer names it, ordered as the Nodes list is (nodeOrder). nodes holds
// every node record by id.
//
// Each copy is judged against the owner's, as the owner last reported it,
// and against the generation of the synced record (copyState). With no
// owner, before the container first runs, or no report of the owner's
// copy, it is judged against the furthest copy the nodes report: the one
// placement would start the container on.
func (c copySight) copiesOf(name string, fields *pb.WorkloadFields, nodes map[string]*pb.NodeRecord) []*pb.SyncedCopy {
	if len(fields.GetSynced()) == 0 {
		return nil
	}
	owner, owned := c.owners[name]
	ids := slices.Clone(fields.GetNodes())
	if owned && !slices.Contains(ids, owner.Owner.String()) {
		ids = append(ids, owner.Owner.String())
	}
	var holders []*pb.NodeRecord
	for _, id := range ids {
		if rec, ok := nodes[id]; ok && rec.GetState() == pb.NodeState_NODE_STATE_APPROVED {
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
		if owned {
			judge.owner, judge.generation = owner.Owner, owner.Generation
			judge.reference, ok = c.position(owner.Owner, name, folder)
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
				State:    judge.state(id, c.connected[id], p),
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
	owner      uuid.UUID                 // the synced record's owner; uuid.Nil with no record
	generation uint64                    // the synced record's generation, from 1; 0 with no record
}

// state returns how p, node's copy, stands: down when node isn't
// connected; catching up when the copy differs or is partly copied, as only
// a copy that isn't the owner's mounted one can be, or holds calls of a
// later generation than the record's, which a catch-up from the owner's
// throws away; for the owner's own copy, not synced when it says so, and in
// sync otherwise; for any other, behind when it holds fewer calls than the
// reference, and in sync otherwise.
//
// A copy ahead of the reference holds every call the reference does. The
// nodes report at different moments, so a copy that took the owner's calls
// since its last report is ahead of it; and in a takeover the copy the
// owner catches up from is ahead of the owner's.
func (y yardstick) state(node uuid.UUID, connected bool, p membership.MirrorPosition) pb.SyncedState {
	isOwner := y.owner != uuid.Nil && node == y.owner
	switch {
	case !connected:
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
