package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/store"
)

// updatesService serves UpdatesService, as public.proto states, on the node
// that leads.
type updatesService struct{ updates *Updates }

// Releases is where the releases of Homestead are found, as release.Fetcher
// finds them: each by its manifest, once its signature holds.
type Releases interface {
	Latest(ctx context.Context) (release.Manifest, error)
	Release(ctx context.Context, version string) (release.Manifest, error)
}

// Updates updates Homestead itself across the cluster, on the node that leads.
// How far the update is is in the update record, from which the next leader
// carries on (updaterun.go). The node runs Run beside the API, which
// UpdatesService shares one with.
type Updates struct {
	Node     Node
	Releases Releases
	// Install has node install the release version, and follows it, as
	// PeerService.InstallRelease states, whose arguments and errors it has:
	// begun is told each state as it begins.
	Install func(ctx context.Context, node uuid.UUID, version string, installing bool, within time.Duration, begun func(pb.NodeUpdateState) error) error
	// Confirm returns nil once a store peer holds what this node had stored as
	// it was called: one other than node, which is about to restart, or node if
	// it is the only one; with no store peer it does at once. Otherwise it
	// returns why none does.
	Confirm func(ctx context.Context, node uuid.UUID) error
	Errors  Errors
	Log     *slog.Logger

	lookMu    sync.Mutex
	newest    string    // the newest release, as the last look that found one did; "" if none has
	looked    time.Time // when this node last looked; zero if it hasn't
	lookError string    // what the last look failed with, in a few words

	callMu sync.Mutex
	call   *installCall // the call of Install under way; nil if none is
}

func (s updatesService) Status(context.Context, *pb.UpdatesServiceStatusRequest) (*pb.UpdatesServiceStatusResponse, error) {
	status, err := s.updates.status()
	if err != nil {
		return nil, err
	}
	return &pb.UpdatesServiceStatusResponse{Status: status}, nil
}

func (s updatesService) Check(ctx context.Context, _ *pb.UpdatesServiceCheckRequest) (*pb.UpdatesServiceCheckResponse, error) {
	if err := s.updates.Node.CheckLeading(); err != nil {
		return nil, err
	}
	if _, err := s.updates.look(ctx); err != nil {
		return nil, err
	}
	status, err := s.updates.status()
	if err != nil {
		return nil, err
	}
	return &pb.UpdatesServiceCheckResponse{Status: status}, nil
}

func (s updatesService) Start(ctx context.Context, req *pb.UpdatesServiceStartRequest) (*pb.UpdatesServiceStartResponse, error) {
	if err := s.updates.start(ctx, req.GetVersion()); err != nil {
		return nil, err
	}
	status, err := s.updates.status()
	if err != nil {
		return nil, err
	}
	return &pb.UpdatesServiceStartResponse{Status: status}, nil
}

func (s updatesService) Stop(context.Context, *pb.UpdatesServiceStopRequest) (*pb.UpdatesServiceStopResponse, error) {
	if err := s.updates.stop(); err != nil {
		return nil, err
	}
	status, err := s.updates.status()
	if err != nil {
		return nil, err
	}
	return &pb.UpdatesServiceStopResponse{Status: status}, nil
}

// look finds the newest release, and remembers it, or why it found none.
func (u *Updates) look(ctx context.Context) (release.Manifest, error) {
	m, err := u.Releases.Latest(ctx)
	if ctx.Err() != nil {
		return release.Manifest{}, ctx.Err() // the caller is gone: that says nothing of the releases
	}
	u.lookMu.Lock()
	defer u.lookMu.Unlock()
	u.looked, u.lookError = u.Node.Clock().Now(), ""
	if err != nil {
		u.lookError = fewWords(err)
		return release.Manifest{}, releaseError(err)
	}
	u.newest = m.Version
	return m, nil
}

// releaseError is err, a look for a release that failed, as the caller hears
// it.
func releaseError(err error) error {
	code := connect.CodeAborted
	switch {
	case errors.Is(err, release.ErrUnreachable):
		code = connect.CodeUnavailable
	case errors.Is(err, release.ErrNoRelease):
		code = connect.CodeNotFound
	}
	return connect.NewError(code, fewWords(err)).WithCause(err)
}

// maxFewWords is the most characters that fewWords returns.
const maxFewWords = 160

// fewWords is err's message as the update record holds it, and pages show it:
// one line, short, and with nothing in it but text, for it may come from
// another node or a release.
func fewWords(err error) string {
	line := records.Line(words(err))
	if r := []rune(line); len(r) > maxFewWords {
		return string(r[:maxFewWords-1]) + "…"
	}
	return line
}

// start begins the update of the cluster to the release version, the newest if
// it is "". It changes nothing if it fails.
func (u *Updates) start(ctx context.Context, version string) error {
	if err := u.Node.CheckLeading(); err != nil {
		return err
	}
	if err := checkIdle(u.Node.Store()); err != nil {
		return err
	}
	m, err := u.release(ctx, version)
	if err != nil {
		return err
	}
	_, err = u.Node.WriteRecords(func(st *store.Store) ([]store.Record, error) {
		// Another Start may have come first.
		if err := checkIdle(st); err != nil {
			return nil, err
		}
		rec, err := u.newUpdate(st, m)
		if err != nil {
			return nil, err
		}
		r, err := records.RecordOfUpdate(rec)
		return []store.Record{r}, err
	})
	if err != nil {
		return err
	}
	u.Log.Info("an update of Homestead was started", "version", m.Version)
	return nil
}

// release returns the manifest of the release version, the newest if it is "".
func (u *Updates) release(ctx context.Context, version string) (release.Manifest, error) {
	if version == "" {
		return u.look(ctx)
	}
	if err := release.CheckVersion(version); err != nil {
		return release.Manifest{}, connect.NewError(connect.CodeInvalidArgument, fewWords(err)).WithCause(err)
	}
	m, err := u.Releases.Release(ctx, version)
	if err != nil {
		return release.Manifest{}, releaseError(err)
	}
	return m, nil
}

// checkIdle refuses an update while the cluster can't hold the record of one,
// and while one runs, or a node of one that was stopped is still under way.
func checkIdle(st *store.Store) error {
	if err := records.CheckLevel(st, records.LevelOf(store.KindUpdate)); err != nil {
		return err
	}
	rec, ok, err := records.Update(st)
	if err != nil || !ok {
		return err
	}
	if rec.GetState() == pb.UpdateState_UPDATE_STATE_RUNNING {
		return connect.NewError(connect.CodeFailedPrecondition, "an update runs")
	}
	if n := nodeUnderWay(rec); n != nil {
		name := n.GetId()
		if id, err := uuid.Parse(name); err == nil {
			if member, ok, err := records.Node(st, id); err != nil {
				return err
			} else if ok {
				name = member.GetName()
			}
		}
		return connect.NewError(connect.CodeFailedPrecondition, name+" is being updated")
	}
	return nil
}

// newUpdate returns the record of an update of every member to the release m,
// its first turn given, once every member can take it. What a node still owes
// of the last update goes over (carryOver).
func (u *Updates) newUpdate(st *store.Store, m release.Manifest) (*pb.UpdateRecord, error) {
	level, err := records.ClusterLevel(st)
	if err != nil {
		return nil, err
	}
	if m.DataLevel < level {
		return nil, connect.NewError(connect.CodeFailedPrecondition, m.Version+" can't read this cluster's data")
	}
	all, err := u.machines(st)
	if err != nil {
		return nil, err
	}
	last, _, err := records.Update(st)
	if err != nil {
		return nil, err
	}
	now := u.Node.Clock().Now()
	rec := &pb.UpdateRecord{Version: m.Version, State: pb.UpdateState_UPDATE_STATE_RUNNING, Started: timestamppb.New(now)}
	for _, machine := range all.sorted() {
		if err := machine.canTake(m); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		n, err := machine.carryOver(last, m.Version)
		if err != nil {
			return nil, err
		}
		rec.Nodes = append(rec.Nodes, n)
	}
	all.advance(rec, now)
	return rec, nil
}

// carryOver returns the machine's part of a new update to version, which
// follows the update last, nil if there was none. One that failed in last, or
// in one before it and hasn't been judged since (failedBefore), keeps the time
// of that turn, and the containers it had to bring back, but for those that
// are no longer to run on it. If it is off, an update to another release skips
// it until it returns, and one to the same release is refused; unless last
// skipped it too, so that it never failed at that release.
func (m machine) carryOver(last *pb.UpdateRecord, version string) (*pb.NodeUpdate, error) {
	n := &pb.NodeUpdate{Id: m.id, State: pb.NodeUpdateState_NODE_UPDATE_STATE_WAITING}
	i := slices.IndexFunc(last.GetNodes(), func(n *pb.NodeUpdate) bool { return n.GetId() == m.id })
	if i < 0 {
		return n, nil
	}
	was := last.GetNodes()[i]
	if was.GetState() != pb.NodeUpdateState_NODE_UPDATE_STATE_FAILED && !failedBefore(was) {
		return n, nil
	}
	n.Started = was.GetStarted()
	for _, c := range was.GetContainers() {
		if m.assigned[c] {
			n.Containers = append(n.Containers, c)
		}
	}
	if !m.on {
		if last.GetVersion() == version && !isOff(was) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, m.name+" failed and is off")
		}
		n.State = pb.NodeUpdateState_NODE_UPDATE_STATE_OFF
	}
	return n, nil
}

// canTake returns why the machine can't be updated to the release m, naming
// it; nil if it can, or runs it already.
func (m machine) canTake(to release.Manifest) error {
	if m.version == "" {
		return fmt.Errorf("%s hasn't said which release it runs", m.name)
	}
	later, err := release.Compare(m.version, to.Version)
	if err != nil {
		return fmt.Errorf("%s: %w", m.name, err)
	}
	if later > 0 {
		return fmt.Errorf("%s runs %s, which is later", m.name, m.version)
	}
	toOldest, err := release.Compare(m.version, to.Oldest)
	if err != nil {
		return fmt.Errorf("%s: %w", m.name, err)
	}
	if toOldest < 0 {
		return fmt.Errorf("update to %s first: %s runs %s", to.Oldest, m.name, m.version)
	}
	return nil
}

// stop has no further node begun.
func (u *Updates) stop() error {
	_, err := u.Node.WriteRecords(func(st *store.Store) ([]store.Record, error) {
		rec, ok, err := records.Update(st)
		if err != nil {
			return nil, err
		}
		if !ok || !unfinished(rec) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, "no update runs")
		}
		rec.State, rec.Reason = pb.UpdateState_UPDATE_STATE_STOPPED, "by hand"
		r, err := records.RecordOfUpdate(rec)
		return []store.Record{r}, err
	})
	if err != nil {
		return err
	}
	u.Log.Info("the update of Homestead was stopped by hand")
	return nil
}

// status is what UpdatesService answers.
func (u *Updates) status() (*pb.UpdateStatus, error) {
	st := u.Node.Store()
	rec, started, err := records.Update(st)
	if err != nil {
		return nil, err
	}
	all, err := u.machines(st)
	if err != nil {
		return nil, err
	}
	status := &pb.UpdateStatus{}
	u.lookMu.Lock()
	status.Newest, status.CheckError = u.newest, u.lookError
	if !u.looked.IsZero() {
		status.Checked = timestamppb.New(u.looked)
	}
	u.lookMu.Unlock()
	status.Available = slices.ContainsFunc(all.sorted(), func(m machine) bool {
		later, err := release.Compare(status.Newest, m.version)
		return err == nil && later > 0 // a release that can't be compared isn't known to be behind
	})
	if started {
		status.Update = all.statusOf(rec)
	}
	return status, nil
}

// statusOf is the update rec, as UpdatesService answers it.
func (all machines) statusOf(rec *pb.UpdateRecord) *pb.Update {
	update := &pb.Update{Version: rec.GetVersion(), State: rec.GetState(), Detail: rec.GetReason(), Started: rec.GetStarted()}
	byID := map[string]*pb.NodeUpdate{}
	for _, n := range rec.GetNodes() {
		byID[n.GetId()] = n
	}
	var off []string
	for _, m := range all.sorted() {
		n, ok := byID[m.id]
		if !ok {
			continue // it joined since
		}
		node := &pb.UpdateNode{NodeId: m.id, Name: m.name, State: n.GetState(), Detail: n.GetDetail(), Version: m.version}
		switch n.GetState() {
		case pb.NodeUpdateState_NODE_UPDATE_STATE_INSTALLING:
			node.Detail = m.missing(n, rec.GetVersion())
		case pb.NodeUpdateState_NODE_UPDATE_STATE_OFF:
			off = append(off, m.name)
		}
		update.Nodes = append(update.Nodes, node)
	}
	if rec.GetState() == pb.UpdateState_UPDATE_STATE_DONE && len(off) > 0 {
		update.Detail = "but for " + strings.Join(off, ", ") + " (off)"
	}
	return update
}

// updateCheckDetail is the one-line detail of a job's Check.
func updateCheckDetail(res proto.Message) string {
	if status := res.(*pb.UpdatesServiceCheckResponse).GetStatus(); status.GetAvailable() {
		return status.GetNewest() + " available"
	}
	return "up to date"
}

// updateStartDetail is the one-line detail of a job's Start.
func updateStartDetail(res proto.Message) string {
	if update := res.(*pb.UpdatesServiceStartResponse).GetStatus().GetUpdate(); update.GetState() == pb.UpdateState_UPDATE_STATE_RUNNING {
		return update.GetVersion() + " started"
	}
	return "up to date"
}
