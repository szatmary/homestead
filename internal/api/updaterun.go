package api

import (
	"cmp"
	"context"
	"log/slog"
	"maps"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/workload"
)

// How the leader takes the cluster through an update. Every membership.Interval
// it compares the update record with what the nodes report, and writes what
// follows (advance): a node whose turn it is comes back well, or fails; then
// the next has its turn. It is all in the record, so a leader that comes to
// lead midway, on either release, does the same from there. While the node
// whose turn it is still runs an older release, the leader keeps a call of
// PeerService.InstallRelease to it (Install), which begins the install, or
// follows the one that runs, and says why one failed. That it went well only
// the node's next heartbeats say.

const (
	// nodeLimit is how long a node may take, from its turn's start until it is
	// back well.
	nodeLimit = 10 * time.Minute
	// downloadLimit is how much of that the download may take: the rest is
	// for the install and the restart.
	downloadLimit = 7 * time.Minute
)

// machine is a member as an update sees it.
type machine struct {
	id, name string
	version  string // the release it runs, or last reported; "" if it never did
	self     bool   // it is this node, which leads
	on       bool   // it is connected
	mayLead  bool   // it is leader-eligible, by its record
	inStep   bool   // it exchanges records with the cluster, if it may lead
	synced   bool   // it may lead now: it holds the cluster's records
	running  map[string]bool
	assigned map[string]bool // the containers that are to run on it now
}

// machines are the APPROVED members, by ID.
type machines map[string]machine

// machinesOf returns the APPROVED members, as st and the heartbeats that node,
// which leads, hears have them.
func machinesOf(node Node, st *store.Store) (machines, error) {
	nodes, err := records.Nodes(st)
	if err != nil {
		return nil, err
	}
	assigned, err := toRun(st)
	if err != nil {
		return nil, err
	}
	reports := map[string]membership.Peer{}
	for _, p := range node.Table().Connected() {
		reports[p.From.String()] = p
	}
	all := machines{}
	for _, n := range nodes {
		if n.GetState() != pb.NodeState_NODE_STATE_APPROVED {
			continue
		}
		m := machine{
			id: n.GetId(), name: n.GetName(), version: n.GetVersion(), self: n.GetId() == node.ID().String(),
			mayLead: n.GetPriority() != pb.Priority_PRIORITY_NEVER, assigned: assigned[n.GetId()],
		}
		peer, connected := reports[m.id]
		report := peer.Report
		if m.self {
			report = node.SelfReport()
			m.on, m.inStep, m.synced = true, true, true // it leads
		} else if connected {
			m.on, m.inStep, m.synced = true, !peer.OutOfStep() && !peer.Skewed, report.Eligible
		}
		if m.on {
			m.version = report.Version
			m.running = map[string]bool{}
			for _, w := range report.Workloads {
				if w.State == workload.StateRunning {
					m.running[w.Name] = true
				}
			}
		}
		m.version = records.Line(m.version)
		all[m.id] = m
	}
	return all, nil
}

// toRun returns, by node ID, the names of the containers that are to run on
// it: those assigned to it that aren't stopped.
func toRun(st *store.Store) (map[string]map[string]bool, error) {
	assignments, err := records.Assignments(st)
	if err != nil {
		return nil, err
	}
	ws, err := records.Workloads(st)
	if err != nil {
		return nil, err
	}
	runs := map[string]bool{}
	for _, w := range ws {
		runs[w.Name] = !w.Rec.GetStopped()
	}
	on := map[string]map[string]bool{}
	for _, a := range assignments {
		for _, id := range a.Nodes {
			if !runs[a.Name] {
				continue
			}
			if on[id.String()] == nil {
				on[id.String()] = map[string]bool{}
			}
			on[id.String()][a.Name] = true
		}
	}
	return on, nil
}

// sorted returns the machines in the order of every list of nodes.
func (all machines) sorted() []machine {
	return slices.SortedFunc(maps.Values(all), func(a, b machine) int { return nodeOrder(a.name, a.id, b.name, b.id) })
}

// reached reports whether the machine runs version, or a later release.
func (m machine) reached(version string) bool {
	c, err := release.Compare(m.version, version)
	return err == nil && c >= 0 // a release that can't be compared isn't it
}

// missing is what still keeps the machine from being back well on version,
// n being its part of the update, in a few words; "" if it is.
func (m machine) missing(n *pb.NodeUpdate, version string) string {
	switch {
	case !m.on:
		return "not back"
	case !m.reached(version):
		return "still on " + cmp.Or(m.version, "an unknown release")
	case m.mayLead && !m.inStep:
		return "out of step with the cluster"
	case m.mayLead && !m.synced:
		return "its store isn't synced"
	}
	for _, c := range n.GetContainers() {
		if m.assigned[c] && !m.running[c] {
			return c + " isn't running"
		}
	}
	return ""
}

// turn is the place of the machine in the update's order, the lowest first:
// the workers, those that may lead, and the one that leads.
func (m machine) turn() int {
	switch {
	case m.self:
		return 2
	case m.mayLead:
		return 1
	}
	return 0
}

// goesBefore reports whether the node a of an update has its turn before b:
// those that failed before (failedBefore) go first, and then it is by turn.
func (all machines) goesBefore(a, b *pb.NodeUpdate) bool {
	if failed := failedBefore(a); failed != failedBefore(b) {
		return failed
	}
	m, o := all[a.GetId()], all[b.GetId()]
	return cmp.Or(cmp.Compare(m.turn(), o.turn()), nodeOrder(m.name, m.id, o.name, o.id)) < 0
}

// nodeUnderWay returns the node of rec that is being updated; nil if none is.
func nodeUnderWay(rec *pb.UpdateRecord) *pb.NodeUpdate {
	if i := slices.IndexFunc(rec.GetNodes(), records.UpdateUnderWay); i >= 0 {
		return rec.GetNodes()[i]
	}
	return nil
}

// unfinished reports whether further nodes of rec may have a turn: it runs, or
// is done but for nodes that are off.
func unfinished(rec *pb.UpdateRecord) bool {
	return rec.GetState() == pb.UpdateState_UPDATE_STATE_RUNNING ||
		rec.GetState() == pb.UpdateState_UPDATE_STATE_DONE && slices.ContainsFunc(rec.GetNodes(), isOff)
}

func isOff(n *pb.NodeUpdate) bool { return n.GetState() == pb.NodeUpdateState_NODE_UPDATE_STATE_OFF }

// waits reports whether the turn of n is still to come.
func waits(n *pb.NodeUpdate) bool {
	return n.GetState() == pb.NodeUpdateState_NODE_UPDATE_STATE_WAITING || isOff(n)
}

// failedBefore reports whether n, whose turn is still to come, failed in an
// update before this one (machine.carryOver): it holds when that turn came.
func failedBefore(n *pb.NodeUpdate) bool { return waits(n) && n.GetStarted() != nil }

// advance takes rec as far as it goes now. A node that was removed is taken
// out. The one under way comes back, or runs out of time, which stops the
// update; meanwhile nothing else changes. Then, unless the update is stopped,
// the next node has its turn; with none left, the update is done. A node that
// is off is passed over until it returns, and one that is well on the release
// already has no turn. One that failed before isn't passed over once it has
// been on in this update: it has its turn, and with it the time to return.
func (all machines) advance(rec *pb.UpdateRecord, now time.Time) {
	rec.Nodes = slices.DeleteFunc(rec.GetNodes(), func(n *pb.NodeUpdate) bool {
		_, member := all[n.GetId()]
		return !member
	})
	if n := nodeUnderWay(rec); n != nil {
		m := all[n.GetId()]
		switch missing := m.missing(n, rec.GetVersion()); {
		case missing == "":
			n.State = pb.NodeUpdateState_NODE_UPDATE_STATE_DONE
		case now.Sub(n.GetStarted().AsTime()) >= nodeLimit:
			fail(rec, n, m.name, missing+" after 10 minutes")
		default:
			if m.on && m.reached(rec.GetVersion()) {
				n.State = pb.NodeUpdateState_NODE_UPDATE_STATE_INSTALLING // its call may not have said so
			}
			return
		}
	}
	if !unfinished(rec) {
		return
	}
	var next *pb.NodeUpdate
	for _, n := range rec.GetNodes() {
		m := all[n.GetId()]
		if !waits(n) {
			continue
		}
		switch {
		case !m.on && failedBefore(n) && !isOff(n):
		case !m.on:
			n.State = pb.NodeUpdateState_NODE_UPDATE_STATE_OFF
			continue
		case m.missing(n, rec.GetVersion()) == "":
			n.State = pb.NodeUpdateState_NODE_UPDATE_STATE_DONE
			continue
		}
		n.State = pb.NodeUpdateState_NODE_UPDATE_STATE_WAITING
		if next == nil || all.goesBefore(n, next) {
			next = n
		}
	}
	if next == nil {
		rec.State = pb.UpdateState_UPDATE_STATE_DONE
		return
	}
	rec.State = pb.UpdateState_UPDATE_STATE_RUNNING
	m := all[next.GetId()]
	next.State, next.Started = pb.NodeUpdateState_NODE_UPDATE_STATE_DOWNLOADING, timestamppb.New(now)
	if m.reached(rec.GetVersion()) {
		next.State = pb.NodeUpdateState_NODE_UPDATE_STATE_INSTALLING // it only isn't well yet
	}
	for c := range m.running {
		if !slices.Contains(next.GetContainers(), c) {
			next.Containers = append(next.Containers, c)
		}
	}
	slices.Sort(next.GetContainers())
}

// fail has the node n of rec, called name, be one that failed, for why, which
// stops the update.
func fail(rec *pb.UpdateRecord, n *pb.NodeUpdate, name, why string) {
	n.State, n.Detail = pb.NodeUpdateState_NODE_UPDATE_STATE_FAILED, why
	rec.State, rec.Reason = pb.UpdateState_UPDATE_STATE_STOPPED, name+": "+why
}

// Run takes the cluster's update on while this node leads, until ctx ends.
func (u *Updates) Run(ctx context.Context) error {
	failures := failurelog.New[struct{}](u.Log, slog.LevelError, "")
	wake, stop := newWaiter(u.Node, map[store.Kind]bool{store.KindUpdate: true}, false)
	defer stop()
	for {
		if u.Node.IsLeader() {
			switch err := u.step(); {
			case err == nil, u.Errors.notLeading(err):
				failures.Recovered(struct{}{}, "the update of Homestead goes on")
			default:
				failures.Failed(struct{}{}, "the update of Homestead can't go on", err)
			}
		}
		if woken, _, err := wake.wait(ctx); !woken || err != nil {
			return err
		}
	}
}

// step takes the update as far as it goes now, and has the node whose turn it
// is called. With no update to take on it reads one record and no more.
func (u *Updates) step() error {
	rec, ok, err := records.Update(u.Node.Store())
	if err != nil || !ok {
		return err
	}
	if !u.due(rec) {
		u.endCall()
		return nil
	}
	next, all, changed, err := u.advanced(u.Node.Store())
	if err != nil {
		return err
	}
	if changed {
		// A Stop, or the end of a call, may have come first: it goes on from
		// what the store holds now.
		_, err := u.Node.WriteRecords(func(st *store.Store) (recs []store.Record, err error) {
			if next, all, changed, err = u.advanced(st); err != nil || !changed {
				return nil, err
			}
			r, err := records.RecordOfUpdate(next)
			return []store.Record{r}, err
		})
		if err != nil {
			return err
		}
		u.logUpdate(next)
	}
	return u.keepCall(next, all)
}

// due reports whether there is anything to do for rec now: a node is under
// way, or more are to come, of which one is on.
func (u *Updates) due(rec *pb.UpdateRecord) bool {
	if nodeUnderWay(rec) != nil || rec.GetState() == pb.UpdateState_UPDATE_STATE_RUNNING {
		return true
	}
	if !unfinished(rec) {
		return false
	}
	return slices.ContainsFunc(u.Node.Table().Connected(), func(p membership.Peer) bool {
		return slices.ContainsFunc(rec.GetNodes(), func(n *pb.NodeUpdate) bool { return isOff(n) && n.GetId() == p.From.String() })
	})
}

// advanced returns the update that st holds, which there is, taken as far as
// it goes now (advance), the machines it was by, and whether that changed it.
func (u *Updates) advanced(st *store.Store) (rec *pb.UpdateRecord, all machines, changed bool, err error) {
	if rec, _, err = records.Update(st); err != nil {
		return nil, nil, false, err
	}
	if all, err = machinesOf(u.Node, st); err != nil {
		return nil, nil, false, err
	}
	was := proto.CloneOf(rec)
	all.advance(rec, u.Node.Clock().Now())
	return rec, all, !proto.Equal(was, rec), nil
}

// logUpdate logs where the update rec is.
func (u *Updates) logUpdate(rec *pb.UpdateRecord) {
	level := slog.LevelInfo
	if rec.GetState() == pb.UpdateState_UPDATE_STATE_STOPPED {
		level = slog.LevelWarn
	}
	u.Log.Log(context.Background(), level, "the update of Homestead", "version", rec.GetVersion(), "state", rec.GetState(), "why", rec.GetReason(), "node", nodeUnderWay(rec).GetId())
}

// nodeTurn is one node's turn in one update.
type nodeTurn struct {
	node, version string
	started       int64 // in nanoseconds
}

func turnOf(rec *pb.UpdateRecord, n *pb.NodeUpdate) nodeTurn {
	return nodeTurn{node: n.GetId(), version: rec.GetVersion(), started: n.GetStarted().AsTime().UnixNano()}
}

// installCall is a call of Install under way, for a node's turn.
type installCall struct {
	turn   nodeTurn
	cancel context.CancelFunc
}

// keepCall has a call of Install under way while the node under way in rec, if
// one is, is on and runs an older release, and no other call. It returns once
// the call has begun. The node hears of it only once another store node, not the
// one to restart if there is a choice, holds rec (Confirm). So if this node
// dies, rec is not lost with it. That is one node, not all: with three store
// nodes or more, one that doesn't hold rec yet may lead next, and goes by the
// record before it until the two have synced.
func (u *Updates) keepCall(rec *pb.UpdateRecord, all machines) error {
	n := nodeUnderWay(rec)
	if n == nil {
		u.endCall()
		return nil
	}
	m := all[n.GetId()]
	node, err := uuid.Parse(n.GetId())
	if err != nil {
		return err
	}
	turn := turnOf(rec, n)
	u.callMu.Lock()
	defer u.callMu.Unlock()
	if u.call != nil && u.call.turn == turn {
		return nil
	}
	if u.call != nil {
		u.call.cancel()
		u.call = nil
	}
	if !m.on || m.reached(rec.GetVersion()) {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	call := &installCall{turn: turn, cancel: cancel}
	installing := n.GetState() == pb.NodeUpdateState_NODE_UPDATE_STATE_INSTALLING
	if err := u.Node.WhileLeading(func(leading context.Context) {
		defer cancel()
		defer context.AfterFunc(leading, cancel)()
		if err := u.Confirm(ctx, node); err == nil {
			within := downloadLimit - u.Node.Clock().Now().Sub(n.GetStarted().AsTime())
			u.install(ctx, turn, m.name, func() error {
				return u.Install(ctx, node, turn.version, installing, within, func(s pb.NodeUpdateState) error { return u.begun(turn, s) })
			})
		} else if ctx.Err() == nil {
			u.Log.Info("no other node is known to hold the record of the update yet", "err", err) // the next step tries again
		}
		u.callMu.Lock()
		defer u.callMu.Unlock()
		if u.call == call {
			u.call = nil
		}
	}); err != nil {
		cancel()
		return err
	}
	u.call = call
	return nil
}

// endCall ends the call of Install under way, if one is. What the node does
// goes on.
func (u *Updates) endCall() {
	u.callMu.Lock()
	defer u.callMu.Unlock()
	if u.call != nil {
		u.call.cancel()
		u.call = nil
	}
}

// install makes the call do for turn, of the node called name, and records why
// the install failed, if the node said that it did. Any other end says nothing
// of the install: the node restarts, or can't be reached now. Its heartbeats
// tell, and the next step calls again if there is reason to.
func (u *Updates) install(ctx context.Context, turn nodeTurn, name string, do func() error) {
	err := do()
	switch connect.CodeOf(err) {
	case connect.CodeAborted, connect.CodeFailedPrecondition, connect.CodeInvalidArgument:
	default:
		if err != nil && ctx.Err() == nil {
			u.Log.Info("the call to a node that is being updated ended", "node", name, "err", err)
		}
		return
	}
	u.Log.Warn("a node wasn't updated", "node", name, "version", turn.version, "err", err)
	if err := u.edit(turn, func(rec *pb.UpdateRecord, n *pb.NodeUpdate) { fail(rec, n, name, fewWords(err)) }); err != nil && !u.Errors.notLeading(err) {
		u.Log.Error("why a node wasn't updated can't be stored", "node", name, "err", err)
	}
}

// begun records that the node of turn began state.
func (u *Updates) begun(turn nodeTurn, state pb.NodeUpdateState) error {
	if state != pb.NodeUpdateState_NODE_UPDATE_STATE_INSTALLING {
		return nil // its turn began so
	}
	return u.edit(turn, func(_ *pb.UpdateRecord, n *pb.NodeUpdate) { n.State = state })
}

// edit makes change to the update record and the node of turn in it, if it is
// still that node's turn.
func (u *Updates) edit(turn nodeTurn, change func(*pb.UpdateRecord, *pb.NodeUpdate)) error {
	_, err := u.Node.WriteRecords(func(st *store.Store) ([]store.Record, error) {
		rec, ok, err := records.Update(st)
		if err != nil || !ok {
			return nil, err
		}
		n := nodeUnderWay(rec)
		if n == nil || turnOf(rec, n) != turn {
			return nil, nil
		}
		was := proto.CloneOf(rec)
		change(rec, n)
		if proto.Equal(was, rec) {
			return nil, nil
		}
		r, err := records.RecordOfUpdate(rec)
		return []store.Record{r}, err
	})
	return err
}
