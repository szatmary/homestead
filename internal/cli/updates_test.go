package cli

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
)

// stubUpdates is an UpdatesService that records the calls. Status answers what
// status holds, one a call, and the last of them from then on; nil for no
// known leader. The others answer check, start and stop, or fail with err.
type stubUpdates struct {
	pbconnect.UnimplementedUpdatesServiceHandler
	calls              *calls
	status             []*pb.UpdateStatus
	asked              *int
	check, start, stop *pb.UpdateStatus
	err                error
}

func (s stubUpdates) Status(context.Context, *pb.UpdatesServiceStatusRequest) (*pb.UpdatesServiceStatusResponse, error) {
	status := s.status[min(*s.asked, len(s.status)-1)]
	*s.asked++
	if status == nil {
		return nil, connect.NewError(connect.CodeUnavailable, "no leader is known")
	}
	return &pb.UpdatesServiceStatusResponse{Status: status}, nil
}

func (s stubUpdates) Check(context.Context, *pb.UpdatesServiceCheckRequest) (*pb.UpdatesServiceCheckResponse, error) {
	s.calls.add("Check")
	if s.check == nil {
		return nil, s.err
	}
	return &pb.UpdatesServiceCheckResponse{Status: s.check}, nil
}

func (s stubUpdates) Start(_ context.Context, req *pb.UpdatesServiceStartRequest) (*pb.UpdatesServiceStartResponse, error) {
	s.calls.add("Start " + req.GetVersion())
	if s.start == nil {
		return nil, s.err
	}
	return &pb.UpdatesServiceStartResponse{Status: s.start}, nil
}

func (s stubUpdates) Stop(context.Context, *pb.UpdatesServiceStopRequest) (*pb.UpdatesServiceStopResponse, error) {
	s.calls.add("Stop")
	if s.stop == nil {
		return nil, s.err
	}
	return &pb.UpdatesServiceStopResponse{Status: s.stop}, nil
}

// updatesUser is a user of a cluster whose UpdatesService is s. Time passes for
// them only as the tool sleeps, and as each Status is answered: a second.
func updatesUser(t *testing.T, s stubUpdates) (*user, *calls) {
	t.Helper()
	s.asked = new(int)
	node := newStubNode(t, func(rpc *connect.Server, c *calls) {
		s.calls = c
		pbconnect.RegisterUpdatesServiceHandler(rpc, s)
	})
	u := userOn(t, t.TempDir())
	now := time.Now()
	u.env.Sleep = func(d time.Duration) { now = now.Add(d) }
	u.env.Now = func() time.Time { return now }
	node.loggedIn(t, u, stubToken, stubTokenID)
	return u, node.calls
}

// began is when the update of these tests was started.
var began = time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)

// updateStatus is the answer of the server that says summary, of an update to
// v0.2.0 that stands at state; nodes are its nodes' names and summaries.
func updateStatus(state pb.UpdateState, summary string, nodes ...string) *pb.UpdateStatus {
	update := &pb.Update{Version: "v0.2.0", State: state, Started: timestamppb.New(began)}
	for pair := range slices.Chunk(nodes, 2) {
		node := &pb.UpdateNode{NodeId: "id-of-" + pair[0], Name: pair[0], Summary: pair[1], Version: "v0.1.0", State: pb.NodeUpdateState_NODE_UPDATE_STATE_INSTALLING}
		switch pair[1] {
		case "waiting":
			node.State = pb.NodeUpdateState_NODE_UPDATE_STATE_WAITING
		case "done":
			node.State, node.Version = pb.NodeUpdateState_NODE_UPDATE_STATE_DONE, "v0.2.0"
		}
		update.Nodes = append(update.Nodes, node)
	}
	return &pb.UpdateStatus{Newest: "v0.2.0", Summary: summary, Update: update}
}

const (
	updateRuns    = pb.UpdateState_UPDATE_STATE_RUNNING
	updateStopped = pb.UpdateState_UPDATE_STATE_STOPPED
	updateDone    = pb.UpdateState_UPDATE_STATE_DONE
)

var (
	noUpdateYet = &pb.UpdateStatus{}
	available   = &pb.UpdateStatus{Newest: "v0.2.0", Available: true, Summary: "v0.2.0 available", Offer: "v0.2.0"}
	upToDate    = &pb.UpdateStatus{Newest: "v0.2.0"}
	underWay    = updateStatus(updateRuns, "v0.2.0 installing", "node-b", "installing", "node-a", "waiting")
	halfWay     = updateStatus(updateRuns, "v0.2.0 installing", "node-b", "done", "node-a", "installing")
	finished    = updateStatus(updateDone, "", "node-b", "done", "node-a", "done")
	failed      = updateStatus(updateStopped, "v0.2.0 stopped: node-b: disk full", "node-b", "failed: disk full", "node-a", "waiting")
)

const (
	toUpdate = "Updating every machine to v0.2.0, one at a time. Containers keep running; each machine's daemon restarts.\n"
	progress = "node-b: installing\nnode-b: done\nnode-a: installing\nnode-a: done\n"
	arrived  = "Every machine runs v0.2.0.\n"
)

// homestead update checks for the newest release, starts the update to it, and
// follows it to the end.
func TestUpdate(t *testing.T) {
	u, calls := updatesUser(t, stubUpdates{
		status: []*pb.UpdateStatus{noUpdateYet, underWay, halfWay, finished},
		check:  available, start: underWay,
	})
	if r := u.succeeds(t, "", "update"); r.stdout != toUpdate+progress+arrived {
		t.Errorf("update = %v, want stdout %q", r, toUpdate+progress+arrived)
	}
	if want := "Check, Start v0.2.0"; calls.String() != want {
		t.Errorf("calls = %q, want %q", calls, want)
	}

	// To a release that is named, with no check.
	u, calls = updatesUser(t, stubUpdates{status: []*pb.UpdateStatus{finished}, start: underWay})
	u.succeeds(t, "", "update", "v0.2.0")
	if want := "Start v0.2.0"; calls.String() != want {
		t.Errorf("calls = %q, want %q", calls, want)
	}
}

// On a terminal it asks first, and starts nothing without a yes.
func TestUpdateAsksFirst(t *testing.T) {
	for _, tc := range []struct{ answer, calls string }{
		{"y\n", "Check, Start v0.2.0"}, {"\n", "Check"}, {"no\n", "Check"},
	} {
		u, calls := updatesUser(t, stubUpdates{status: []*pb.UpdateStatus{noUpdateYet, finished}, check: available, start: underWay})
		u.env.IsTerminal = true
		r := u.succeeds(t, tc.answer, "update")
		if !strings.HasPrefix(r.stdout, toUpdate+"Update now? [y/N] ") || calls.String() != tc.calls {
			t.Errorf("update, answered %q = %v, with the calls %q, want %q", tc.answer, r, calls, tc.calls)
		}
	}
}

// With nothing to start it starts nothing: it says how things stand, and fails
// if the update that there is can't be started.
func TestUpdateWithNothingToStart(t *testing.T) {
	blocked := proto.CloneOf(available)
	blocked.Offer, blocked.Blocked = "", "update node-b first"
	leftOff := updateStatus(updateDone, "v0.2.0 installed, but for node-d (off)")
	for _, tc := range []struct {
		name           string
		check          *pb.UpdateStatus
		code           int
		stdout, stderr string
	}{
		{"up to date", upToDate, 0, "Up to date.\n", ""},
		{"a machine is off", leftOff, 0, "v0.2.0 installed, but for node-d (off)\n", ""},
		{"blocked", blocked, 1, "", "homestead: v0.2.0 available. It can't be started yet: update node-b first\n"},
		{"the check fails", nil, 1, "", "homestead: the cluster can't do this now: no answer from github.com\n"},
	} {
		u, calls := updatesUser(t, stubUpdates{
			status: []*pb.UpdateStatus{noUpdateYet}, check: tc.check,
			err: connect.NewError(connect.CodeUnavailable, "no answer from github.com"),
		})
		if r := u.run("", "update"); r.code != tc.code || r.stdout != tc.stdout || r.stderr != tc.stderr || calls.String() != "Check" {
			t.Errorf("%s: update = %v, with the calls %q", tc.name, r, calls)
		}
	}
}

// An update that runs already is followed, with no check and no question.
func TestUpdateFollowsTheOneThatRuns(t *testing.T) {
	u, calls := updatesUser(t, stubUpdates{status: []*pb.UpdateStatus{halfWay, finished}})
	u.env.IsTerminal = true
	if r := u.succeeds(t, "", "update"); r.stdout != "v0.2.0 installing\n"+progress[len("node-b: installing\n"):]+arrived || calls.String() != "" {
		t.Errorf("update = %v, with the calls %q", r, calls)
	}
}

// An update that stops, or that another follows, ends the command with exit 1;
// one that leaves out a machine that is off doesn't.
func TestUpdateEnds(t *testing.T) {
	another := proto.CloneOf(underWay)
	another.Update.Started = timestamppb.New(began.Add(time.Hour))
	leftOff := updateStatus(updateDone, "v0.2.0 installed, but for node-d (off)", "node-b", "done")
	leftOff.Update.Detail = "but for node-d (off)"
	newer := updateStatus(updateDone, "v0.3.0 available", "node-b", "done")
	for _, tc := range []struct {
		name   string
		last   *pb.UpdateStatus
		code   int
		stdout string // its last line
		stderr string
	}{
		{"stopped", failed, 1, "node-b: failed: disk full\n", "homestead: v0.2.0 stopped: node-b: disk full\n"},
		{"another", another, 1, "node-b: installing\n", "homestead: another update was started meanwhile: homestead update status shows it\n"},
		{"a newer one is out", newer, 0, arrived + "v0.3.0 available\n", ""},
		{"off", leftOff, 0, "v0.2.0 installed, but for node-d (off)\n", ""},
	} {
		u, _ := updatesUser(t, stubUpdates{status: []*pb.UpdateStatus{underWay, tc.last}, start: underWay})
		if r := u.run("", "update", "v0.2.0"); r.code != tc.code || !strings.HasSuffix(r.stdout, tc.stdout) || r.stderr != tc.stderr {
			t.Errorf("%s: update = %v, want exit %d, stdout ending %q, stderr %q", tc.name, r, tc.code, tc.stdout, tc.stderr)
		}
	}
}

// The node that answers restarts as it is updated: a while with no answer isn't
// worth a word, a longer one is said once, and in the end the command gives up.
// A leader that doesn't hold the update yet is no answer either.
func TestUpdateLosesTouch(t *testing.T) {
	const lost = "No answer from the cluster for 2 minutes: still trying\n"
	silence := func(d time.Duration, then ...*pb.UpdateStatus) []*pb.UpdateStatus {
		return append(append([]*pb.UpdateStatus{underWay}, make([]*pb.UpdateStatus, d/followPause)...), then...)
	}
	for _, tc := range []struct {
		name   string
		status []*pb.UpdateStatus
		says   bool
	}{
		{"for a minute", silence(time.Minute, finished), false},
		{"for five minutes", silence(5*time.Minute, finished), true},
		{"with an answer between", silence(90*time.Second, silence(90*time.Second, finished)...), false},
		{"with no update known", []*pb.UpdateStatus{underWay, noUpdateYet, finished}, false},
	} {
		u, _ := updatesUser(t, stubUpdates{status: tc.status, start: underWay})
		r := u.succeeds(t, "", "update", "v0.2.0")
		if said := strings.Count(r.stdout, lost); said > 1 || (said == 1) != tc.says || !strings.HasSuffix(r.stdout, arrived) {
			t.Errorf("%s: update = %v, want that it lost touch said once: %v", tc.name, r, tc.says)
		}
	}
	u, _ := updatesUser(t, stubUpdates{status: silence(time.Hour), start: underWay})
	if r := u.run("", "update", "v0.2.0"); r.code != 1 || !strings.Contains(r.stderr, "no answer from the cluster for 15 minutes") || !strings.Contains(r.stderr, "homestead update status") {
		t.Errorf("update with no answer = %v, want exit 1, and what shows how it goes", r)
	}
}

// An interrupt ends the command, not the update, and says so.
func TestUpdateInterrupted(t *testing.T) {
	u, calls := updatesUser(t, stubUpdates{status: []*pb.UpdateStatus{underWay}, start: underWay})
	woken := make(chan struct{})
	t.Cleanup(func() { close(woken) })
	u.env.Sleep = func(time.Duration) {
		interrupt(t)
		<-woken // the command doesn't wait for the pause to end
	}
	const want = "homestead: no longer following. The update goes on: homestead update status shows it, homestead update stop stops it\n"
	if r := u.run("", "update", "v0.2.0"); r.code != 1 || r.stderr != want || calls.String() != "Start v0.2.0" {
		t.Errorf("update, interrupted = %v, with the calls %q, want exit 1, saying %q", r, calls, want)
	}
}

// update check, status and stop say how things stand, in the server's words.
func TestUpdateCheckStatusStop(t *testing.T) {
	blocked := proto.CloneOf(failed)
	blocked.Blocked = "node-b failed and is off"
	unreachable := &pb.UpdateStatus{CheckError: "no answer\x1b[31m from github.com"}
	const table = "NODE    VERSION  STATE\nnode-b  v0.1.0   failed: disk full\nnode-a  v0.1.0   waiting\n"
	for _, tc := range []struct {
		command string
		answers *pb.UpdateStatus
		stdout  string
	}{
		{"check", available, "v0.2.0 available\nhomestead update installs it.\n"},
		{"check", upToDate, "Up to date.\n"},
		{"status", noUpdateYet, "No check yet: homestead update check looks for a newer release.\n"},
		{"status", unreachable, "The last check failed: no answer[31m from github.com\n"},
		{"status", finished, "Up to date.\n"},
		{"status", blocked, "v0.2.0 stopped: node-b: disk full\nIt can't be started again yet: node-b failed and is off\n" + table},
		{"stop", failed, "v0.2.0 stopped: node-b: disk full\n" + table},
	} {
		u, calls := updatesUser(t, stubUpdates{status: []*pb.UpdateStatus{tc.answers}, check: tc.answers, stop: tc.answers})
		if r := u.succeeds(t, "", "update", tc.command); r.stdout != tc.stdout {
			t.Errorf("update %s = %v, want stdout %q", tc.command, r, tc.stdout)
		}
		if want := map[string]string{"check": "Check", "stop": "Stop"}[tc.command]; calls.String() != want {
			t.Errorf("update %s made the calls %q, want %q", tc.command, calls, want)
		}
	}
	u, _ := updatesUser(t, stubUpdates{err: connect.NewError(connect.CodeFailedPrecondition, "no update runs")})
	if r := u.run("", "update", "stop"); r.code != 1 || r.stderr != "homestead: no update runs\n" {
		t.Errorf("update stop with none = %v", r)
	}
}

// v0.1.0 has no UpdatesService, and answers as for any page that isn't there:
// what is to be done is said.
func TestUpdateOfAReleaseThatCannot(t *testing.T) {
	c, addr := newTestCA(t), freeAddr(t)
	c.serveNode(t, addr, http.NotFoundHandler())
	u := userOn(t, t.TempDir())
	stubNode{url: "https://" + addr, ca: c.pem}.loggedIn(t, u, stubToken, stubTokenID)
	for _, args := range [][]string{{"update"}, {"update", "v0.2.0"}, {"update", "check"}, {"update", "status"}, {"update", "stop"}} {
		if r := u.run("", args...); r.code != 1 || !strings.Contains(r.stderr, "can't update itself yet") || !strings.Contains(r.stderr, "installer") {
			t.Errorf("homestead %s = %v, want that it takes the installer", strings.Join(args, " "), r)
		}
	}
}

// Against a real node, whose releases have none.
func TestUpdateOfARealCluster(t *testing.T) {
	c := newCluster(t, noGPU)
	if r := c.admin.succeeds(t, "", "update", "status"); r.stdout != "No check yet: homestead update check looks for a newer release.\n" {
		t.Errorf("update status = %v", r)
	}
	for _, args := range [][]string{{"update"}, {"update", "check"}, {"update", "v0.2.0"}} {
		if r := c.admin.run("", args...); r.code != 1 || r.stderr != "homestead: no such release\n" {
			t.Errorf("homestead %s = %v", strings.Join(args, " "), r)
		}
	}
	if r := c.admin.run("", "update", "stop"); r.stderr != "homestead: no update runs\n" {
		t.Errorf("update stop = %v", r)
	}
	if r := c.admin.run("", "update", "2"); r.code != 1 || !strings.Contains(r.stderr, "can't read the version") {
		t.Errorf("update to no version = %v", r)
	}
}
