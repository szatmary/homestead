package api

import (
	"errors"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/enumword"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/store"
)

// What is said of updates of Homestead: the answers of UpdatesService, whose
// words the page, the commands and the assistants' tools show as they are; the
// details of the jobs that call it; and what the Doctor reads (UpdateForDoctor).

// status is what UpdatesService answers a caller who may start and stop
// updates, or, unless mayWrite, only read of them.
func (u *Updates) status(mayWrite bool) (*pb.UpdateStatus, error) {
	st := u.Node.Store()
	rec, started, err := records.Update(st)
	if err != nil {
		return nil, err
	}
	all, err := machinesOf(u.Node, st)
	if err != nil {
		return nil, err
	}
	status := &pb.UpdateStatus{}
	u.lookMu.Lock()
	newest := u.newest
	status.Newest, status.CheckError = newest.Version, u.lookError
	if !u.looked.IsZero() {
		status.Checked = timestamppb.New(u.looked)
	}
	u.lookMu.Unlock()
	if started {
		status.Update = all.statusOf(rec)
	}
	status.Available = all.behind(newest.Version) && !covers(rec, status.GetUpdate(), newest.Version)
	status.Found = foundOf(status)
	status.Summary, status.Standing = summaryOf(status), standingOf(status)
	if !mayWrite {
		return status, nil
	}
	if status.GetUpdate().GetState() == pb.UpdateState_UPDATE_STATE_RUNNING {
		status.CanStop = true
		return status, nil
	}
	var offers []release.Manifest
	if status.Available {
		offers = append(offers, newest)
	}
	if status.GetUpdate().GetState() == pb.UpdateState_UPDATE_STATE_STOPPED {
		again, err := takenBefore(st, rec.GetVersion())
		if err != nil {
			return nil, err
		}
		offers = append(offers, again)
	}
	status.Offer, status.Blocked, err = u.offer(st, offers)
	return status, err
}

// behind reports whether version is later than what one of the machines runs.
func (all machines) behind(version string) bool {
	return slices.ContainsFunc(all.sorted(), func(m machine) bool {
		later, err := release.Compare(version, m.version)
		return err == nil && later > 0 // a release that can't be compared isn't known to be behind
	})
}

// covers reports whether the update rec, which is answered as update, is to
// version or a later release, and has yet to reach every node: what is said of
// it is said of version.
func covers(rec *pb.UpdateRecord, update *pb.Update, version string) bool {
	if update.GetState() != pb.UpdateState_UPDATE_STATE_STOPPED && !unfinished(rec) {
		return false
	}
	c, err := release.Compare(rec.GetVersion(), version)
	return err == nil && c >= 0
}

// takenBefore stands for the manifest of version, the release of an update that
// was started: every member could take it then, and what a Start asks of the
// members now is asked of it all the same.
func takenBefore(st *store.Store, version string) (release.Manifest, error) {
	level, err := records.ClusterLevel(st)
	return release.Manifest{Version: version, Oldest: records.OldestRelease, DataLevel: level}, err
}

// offer returns the version of the first of releases that a Start would take
// now, or, if it would refuse each, why it refuses the first.
func (u *Updates) offer(st *store.Store, releases []release.Manifest) (version, blocked string, err error) {
	for _, m := range releases {
		err := checkIdle(st)
		if err == nil {
			_, err = u.newUpdate(st, m)
		}
		switch {
		case err == nil:
			return m.Version, "", nil
		case !refusal(err):
			return "", "", err
		case blocked == "":
			blocked = fewWords(err)
		}
	}
	return "", blocked, nil
}

// refusal reports whether err, of a Start, refuses the update, and isn't a
// failure of the node.
func refusal(err error) bool {
	_, level := errors.AsType[*records.LevelError](err)
	return level || connect.CodeOf(err) == connect.CodeFailedPrecondition
}

// statusOf is the update rec, as UpdatesService answers it. Of one that was
// stopped, a node that is well on the release is DONE however it came to be, as
// by hand; and so is the update, once each node is.
func (all machines) statusOf(rec *pb.UpdateRecord) *pb.Update {
	update := &pb.Update{Version: rec.GetVersion(), State: rec.GetState(), Detail: rec.GetReason(), Started: rec.GetStarted()}
	stopped := rec.GetState() == pb.UpdateState_UPDATE_STATE_STOPPED
	byID := map[string]*pb.NodeUpdate{}
	for _, n := range rec.GetNodes() {
		byID[n.GetId()] = n
	}
	var off []string
	left := false // a node isn't DONE
	for _, m := range all.sorted() {
		n, ok := byID[m.id]
		if !ok {
			continue // it joined since
		}
		missing := m.missing(n, rec.GetVersion())
		node := &pb.UpdateNode{NodeId: m.id, Name: m.name, State: n.GetState(), Detail: n.GetDetail(), Version: m.version}
		switch {
		case stopped && missing == "":
			node.State, node.Detail = pb.NodeUpdateState_NODE_UPDATE_STATE_DONE, ""
		case n.GetState() == pb.NodeUpdateState_NODE_UPDATE_STATE_INSTALLING:
			node.Detail = missing
		case isOff(n):
			off = append(off, m.name)
		}
		node.Summary = enumword.Plain(node.GetState())
		if node.GetDetail() != "" {
			node.Summary += ": " + node.GetDetail()
		}
		left = left || node.GetState() != pb.NodeUpdateState_NODE_UPDATE_STATE_DONE
		update.Nodes = append(update.Nodes, node)
	}
	if stopped && !left {
		update.State, update.Detail = pb.UpdateState_UPDATE_STATE_DONE, ""
	}
	if rec.GetState() == pb.UpdateState_UPDATE_STATE_DONE && len(off) > 0 {
		update.Detail = "but for " + strings.Join(off, ", ") + " (off)"
	}
	update.Summary = updateSummary(update)
	return update
}

// updateSummary says how update stands, on one line.
func updateSummary(update *pb.Update) string {
	switch v, detail := update.GetVersion(), update.GetDetail(); {
	case update.GetState() == pb.UpdateState_UPDATE_STATE_RUNNING:
		return v + " installing"
	case update.GetState() == pb.UpdateState_UPDATE_STATE_STOPPED && detail == byHand:
		return v + " stopped " + byHand
	case update.GetState() == pb.UpdateState_UPDATE_STATE_STOPPED:
		return v + " stopped: " + detail
	case detail != "":
		return v + " installed, " + detail
	default:
		return v + " installed"
	}
}

// foundOf is what the last look found that a person should see.
func foundOf(status *pb.UpdateStatus) string {
	var says []string
	if status.GetAvailable() {
		says = append(says, status.GetNewest()+" available")
	}
	if status.GetCheckError() != "" {
		says = append(says, "update check failed: "+status.GetCheckError())
	}
	return inOneLine(says...)
}

// summaryOf is what a person should see of the last update and of what was
// found; "" if the one is done everywhere, and the other is nothing.
func summaryOf(status *pb.UpdateStatus) string {
	update := status.GetUpdate()
	if doneEverywhere(update) {
		return status.GetFound()
	}
	return inOneLine(update.GetSummary(), status.GetFound())
}

// doneEverywhere reports whether update is done, with no node that is off left
// to wait for.
func doneEverywhere(update *pb.Update) bool {
	return update.GetState() == pb.UpdateState_UPDATE_STATE_DONE && update.GetDetail() == ""
}

// standingOf is how things stand, for one who asks: there is always something
// to say.
func standingOf(status *pb.UpdateStatus) string {
	if says := summaryOf(status); says != "" {
		return says
	}
	checked := "no recent check for updates"
	if status.GetNewest() != "" {
		checked = upToDate
	}
	return inOneLine(status.GetUpdate().GetSummary(), checked)
}

// inOneLine joins those of says that aren't empty.
func inOneLine(says ...string) string {
	return strings.Join(slices.DeleteFunc(says, func(s string) bool { return s == "" }), "; ")
}

// DoctorsUpdate is what the Doctor needs of the last update.
type DoctorsUpdate struct {
	Running bool
	// Stopped is what there is to say of one that was stopped before each node
	// was updated, on one line.
	Stopped string
	ByHand  bool // Stop stopped it, not a failure
}

// UpdateForDoctor returns the last update as st and the heartbeats that node,
// which leads, hears have it.
func UpdateForDoctor(node Node, st *store.Store) (DoctorsUpdate, error) {
	rec, ok, err := records.Update(st)
	if err != nil || !ok {
		return DoctorsUpdate{}, err
	}
	all, err := machinesOf(node, st)
	if err != nil {
		return DoctorsUpdate{}, err
	}
	update := all.statusOf(rec)
	switch update.GetState() {
	case pb.UpdateState_UPDATE_STATE_RUNNING:
		return DoctorsUpdate{Running: true}, nil
	case pb.UpdateState_UPDATE_STATE_STOPPED:
		return DoctorsUpdate{Stopped: update.GetSummary(), ByHand: update.GetDetail() == byHand}, nil
	}
	return DoctorsUpdate{}, nil
}

// upToDate is said when there is nothing to update.
const upToDate = "up to date"

// updateCheckDetail is the one-line detail of a job's Check.
func updateCheckDetail(res proto.Message) string {
	return res.(*pb.UpdatesServiceCheckResponse).GetStatus().GetStanding()
}

// updateStartDetail is the one-line detail of a job's Start.
func updateStartDetail(res proto.Message) string {
	if update := res.(*pb.UpdatesServiceStartResponse).GetStatus().GetUpdate(); update.GetState() == pb.UpdateState_UPDATE_STATE_RUNNING {
		return update.GetVersion() + " started"
	}
	return upToDate
}
