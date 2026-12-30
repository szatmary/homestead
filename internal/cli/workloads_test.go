package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
)

// stubWorkloads is a WorkloadsService that lists the containers in listed,
// and records the calls that change them.
type stubWorkloads struct {
	pbconnect.UnimplementedWorkloadsServiceHandler
	calls  *calls
	listed []*pb.Workload
	// folders are the network folders List returns.
	folders []*pb.NetworkFolder
	err     error // what Update and Restart answer, when not nil
	// ignored are the lines Create and Update report as ignored.
	ignored []*pb.WorkloadProblem
	// watched are the views each Watch sends, in turn, before it ends: a nil
	// one, or one past the last, ends with err instead.
	watched [][]*pb.Workload
}

func (s stubWorkloads) UpdateImage(_ context.Context, req *pb.WorkloadsServiceUpdateImageRequest) (*pb.WorkloadsServiceUpdateImageResponse, error) {
	s.calls.add("UpdateImage " + req.GetName())
	if s.watched == nil {
		return nil, s.err
	}
	return &pb.WorkloadsServiceUpdateImageResponse{Image: newImage}, nil
}

func (s stubWorkloads) GoBack(_ context.Context, req *pb.WorkloadsServiceGoBackRequest) (*pb.WorkloadsServiceGoBackResponse, error) {
	s.calls.add("GoBack " + req.GetName())
	if s.watched == nil {
		return nil, s.err
	}
	return &pb.WorkloadsServiceGoBackResponse{Image: newImage}, nil
}

// Watch sends one of watched, a later call the next. It ends then if that
// showed a download, and goes on otherwise, as a node's does.
func (s stubWorkloads) Watch(ctx context.Context, _ *pb.WorkloadsServiceWatchRequest, stream pbconnect.WorkloadsServiceWatchServerStream) error {
	s.calls.add("Watch")
	n := strings.Count(s.calls.String(), "Watch")
	if n > len(s.watched) || s.watched[n-1] == nil {
		return s.err
	}
	if err := stream.Send(&pb.WorkloadsServiceWatchResponse{View: &pb.WorkloadsView{Workloads: s.watched[n-1]}}); err != nil {
		return err
	}
	for _, w := range s.watched[n-1] {
		if w.GetImageChange().GetState() == pb.ImageChange_STATE_DOWNLOADING {
			return nil
		}
	}
	<-ctx.Done()
	return ctx.Err()
}

// newImage is the image that the stub's UpdateImage and GoBack begin to.
const newImage = "registry.example.com/team/app@sha256:22"

func (s stubWorkloads) List(context.Context, *pb.WorkloadsServiceListRequest) (*pb.WorkloadsServiceListResponse, error) {
	s.calls.add("List")
	return &pb.WorkloadsServiceListResponse{View: &pb.WorkloadsView{Workloads: s.listed, NetworkFolders: s.folders}}, nil
}

func (s stubWorkloads) Create(_ context.Context, req *pb.WorkloadsServiceCreateRequest) (*pb.WorkloadsServiceCreateResponse, error) {
	s.calls.add(fmt.Sprintf("Create %s %q", req.GetName(), req.GetSource().GetFile()))
	return &pb.WorkloadsServiceCreateResponse{Version: "v1", Ignored: s.ignored}, nil
}

func (s stubWorkloads) Update(_ context.Context, req *pb.WorkloadsServiceUpdateRequest) (*pb.WorkloadsServiceUpdateResponse, error) {
	s.calls.add(fmt.Sprintf("Update %s %s %q", req.GetName(), req.GetVersion(), req.GetSource().GetFile()))
	if s.err != nil {
		return nil, s.err
	}
	return &pb.WorkloadsServiceUpdateResponse{Version: "v2", Ignored: s.ignored}, nil
}

func (s stubWorkloads) Remove(_ context.Context, req *pb.WorkloadsServiceRemoveRequest) (*pb.WorkloadsServiceRemoveResponse, error) {
	s.calls.add("Remove " + req.GetName())
	return &pb.WorkloadsServiceRemoveResponse{}, nil
}

func (s stubWorkloads) Stop(_ context.Context, req *pb.WorkloadsServiceStopRequest) (*pb.WorkloadsServiceStopResponse, error) {
	s.calls.add("Stop " + req.GetName())
	return &pb.WorkloadsServiceStopResponse{}, nil
}

func (s stubWorkloads) Start(_ context.Context, req *pb.WorkloadsServiceStartRequest) (*pb.WorkloadsServiceStartResponse, error) {
	s.calls.add("Start " + req.GetName())
	return &pb.WorkloadsServiceStartResponse{}, nil
}

func (s stubWorkloads) Restart(_ context.Context, req *pb.WorkloadsServiceRestartRequest) (*pb.WorkloadsServiceRestartResponse, error) {
	s.calls.add("Restart " + req.GetName())
	if s.err != nil {
		return nil, s.err
	}
	return &pb.WorkloadsServiceRestartResponse{}, nil
}

// workloadUser is a user logged in to a stub node that serves w, and the
// stub's calls.
func workloadUser(t *testing.T, w stubWorkloads) (*user, *calls) {
	t.Helper()
	s := newStubNode(t, func(rpc *connect.Server, c *calls) {
		w.calls = c
		pbconnect.RegisterWorkloadsServiceHandler(rpc, w)
	})
	u := userOn(t, t.TempDir())
	s.loggedIn(t, u, stubToken, stubTokenID)
	return u, s.calls
}

// definition writes a quadlet file called fileName, holding content, in a new
// directory, and returns its path.
func definition(t *testing.T, fileName, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), fileName)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const whoami = "[Container]\nImage=traefik/whoami:v1.10\n"

func TestWorkloadAddCreates(t *testing.T) {
	u, calls := workloadUser(t, stubWorkloads{})
	r := u.succeeds(t, "", "workload", "add", definition(t, "hello.container", whoami))
	if want := "Added container hello.\n"; r.stdout != want {
		t.Errorf("workload add = %v, want stdout %q", r, want)
	}
	if want := fmt.Sprintf("List, Create hello %q", whoami); calls.String() != want {
		t.Errorf("calls = %q, want %q", calls, want)
	}
}

func TestWorkloadAddPrintsTheIgnoredLines(t *testing.T) {
	ignored := []*pb.WorkloadProblem{
		{Line: 2, Message: "After= is ignored: Homestead decides when containers start"},
		{Line: 5, Message: "[Install] is ignored: Homestead decides when containers start"},
	}
	want := "line 2: After= is ignored: Homestead decides when containers start\n" +
		"line 5: [Install] is ignored: Homestead decides when containers start\n"
	u, _ := workloadUser(t, stubWorkloads{ignored: ignored})
	r := u.succeeds(t, "", "workload", "add", definition(t, "hello.container", whoami))
	if r.stdout != "Added container hello.\n"+want {
		t.Errorf("workload add = %v, want the added line and the notes", r)
	}
	u, _ = workloadUser(t, stubWorkloads{ignored: ignored, listed: []*pb.Workload{{Name: "hello", Version: "v7"}}})
	r = u.succeeds(t, "", "workload", "add", "--replace", definition(t, "hello.container", whoami))
	if r.stdout != "Replaced container hello.\n"+want {
		t.Errorf("workload add of an existing container = %v, want the replaced line and the notes", r)
	}
}

// Without the version it was read at, a file replaces a container only with
// --replace.
func TestWorkloadAddReplaces(t *testing.T) {
	u, calls := workloadUser(t, stubWorkloads{listed: []*pb.Workload{{Name: "other", Version: "x"}, {Name: "hello", Version: "v7"}}})
	r := u.run("", "workload", "add", definition(t, "hello.container", whoami))
	if want := "homestead: a container called hello exists: use \"homestead workload file hello\", or --replace\n"; r.code != 1 || r.stderr != want || calls.String() != "List" {
		t.Errorf("workload add over a container = %v, with the calls %q; want exit 1, saying %q", r, calls, want)
	}
	u, calls = workloadUser(t, stubWorkloads{listed: []*pb.Workload{{Name: "hello", Version: "v7"}}})
	r = u.succeeds(t, "", "workload", "add", definition(t, "hello.container", whoami), "--replace")
	if want := "Replaced container hello.\n"; r.stdout != want {
		t.Errorf("workload add = %v, want stdout %q", r, want)
	}
	if want := fmt.Sprintf("List, Update hello v7 %q", whoami); calls.String() != want {
		t.Errorf("calls = %q, want %q", calls, want)
	}
}

// workload file prints a container's file under a line with its version;
// workload add takes that line off, and replaces the container only at that
// version, --replace or not. The lines it notes are counted in the file as it
// is on disk.
func TestWorkloadFileAndBack(t *testing.T) {
	w := stubWorkloads{
		listed:  []*pb.Workload{{Name: "other"}, {Name: "hello", Version: "v7", File: whoami}},
		ignored: []*pb.WorkloadProblem{{Line: 2, Message: "After= is ignored"}},
	}
	u, _ := workloadUser(t, w)
	printed := u.succeeds(t, "", "workload", "file", "hello").stdout
	if want := "# homestead: version v7\n" + whoami; printed != want {
		t.Errorf("workload file = %q, want %q", printed, want)
	}
	for _, file := range []string{printed, strings.Replace(printed, "\n", "\r\n", 1)} {
		for _, more := range [][]string{nil, {"--replace"}} {
			u, calls := workloadUser(t, w)
			r := u.succeeds(t, "", append([]string{"workload", "add", definition(t, "hello.container", file)}, more...)...)
			if want := "Replaced container hello.\nline 3: After= is ignored\n"; r.stdout != want {
				t.Errorf("workload add = %v, want stdout %q", r, want)
			}
			if want := fmt.Sprintf("Update hello v7 %q", whoami); calls.String() != want {
				t.Errorf("calls = %q, want %q", calls, want)
			}
		}
	}
	for code, says := range map[connect.Code]string{
		connect.CodeAborted:         "homestead: hello changed since you got this file: print it again with \"homestead workload file hello\", redo your changes there, and add that\n",
		connect.CodeNotFound:        "homestead: the cluster's words: to add it, take out the file's first line, its version\n",
		connect.CodeInvalidArgument: "homestead: the cluster's words\nLines are counted without the file's first, its version.\n",
	} {
		w.err = connect.NewError(code, "the cluster's words")
		u, _ := workloadUser(t, w)
		if r := u.run("", "workload", "add", definition(t, "hello.container", printed)); r.code != 1 || r.stdout != "" || r.stderr != says {
			t.Errorf("workload add refused as %v = %v, want exit 1, saying %q", code, r, says)
		}
	}
	u, _ = workloadUser(t, w)
	if r := u.run("", "workload", "file", "gone"); r.code != 1 || r.stderr != "homestead: no container is called gone\n" {
		t.Errorf("workload file of no container = %v", r)
	}
}

// workload update and workload back follow the change to its end, over
// Watches that end, or have no answer, too, and fail as it does. A node may
// show how the container was before the change, the last one's failure too: it
// is believed once it says so again after a pause, or showed the download.
func TestWorkloadUpdateAndBack(t *testing.T) {
	const old = "registry.example.com/team/app@sha256:11"
	view := func(running string, change *pb.ImageChange) []*pb.Workload {
		return []*pb.Workload{{Name: "other"}, {Name: "hello", RunningImage: running, ImageChange: change}}
	}
	downloading := view(old, &pb.ImageChange{State: pb.ImageChange_STATE_DOWNLOADING})
	failed := view(old, &pb.ImageChange{State: pb.ImageChange_STATE_FAILED, Error: "node-a: no \x1b[31mspace left"})
	unchanged, changed := view(old, nil), view(newImage, nil)
	for _, tc := range []struct{ command, call, done string }{
		{"update", "UpdateImage hello", "Updated container hello.\n"},
		{"back", "GoBack hello", "Container hello is back on its previous image.\n"},
	} {
		run := func(w stubWorkloads) (r result, calls *calls, pauses int) {
			u, calls := workloadUser(t, w)
			u.env.Sleep = func(time.Duration) { pauses++ }
			r = u.run("", "workload", tc.command, "hello")
			return r, calls, pauses
		}
		lost := connect.NewError(connect.CodeUnavailable, "no leader is known")
		began := "Downloading " + newImage + "\n"
		for _, w := range []struct {
			watched [][]*pb.Workload
			says    string
		}{
			{[][]*pb.Workload{changed}, ""},
			{[][]*pb.Workload{downloading, changed}, ""},
			{[][]*pb.Workload{downloading, nil, nil, changed}, "No answer from the cluster: trying again\n"},
			{[][]*pb.Workload{failed, downloading, changed}, ""},
			{[][]*pb.Workload{unchanged, changed}, ""},
		} {
			r, calls, pauses := run(stubWorkloads{watched: w.watched, err: lost})
			if want := began + w.says + tc.done; r.code != 0 || r.stdout != want {
				t.Errorf("workload %s = %v, want stdout %q", tc.command, r, want)
			}
			if want := tc.call + strings.Repeat(", Watch", len(w.watched)); calls.String() != want || pauses != len(w.watched)-1 {
				t.Errorf("workload %s made the calls %q, with %d pauses, want %q, with one between two", tc.command, calls, pauses, want)
			}
		}
		for _, w := range []struct {
			says    string
			watched [][]*pb.Workload
			err     error
		}{
			{"up to date", nil, connect.NewError(connect.CodeFailedPrecondition, "up to date")},
			{"hello didn't change: node-a: no [31mspace left", [][]*pb.Workload{downloading, failed}, nil},
			{"hello didn't change: node-a: no [31mspace left", [][]*pb.Workload{failed, failed}, nil},
			{"hello didn't change: one two three", [][]*pb.Workload{downloading, view(old, &pb.ImageChange{State: pb.ImageChange_STATE_FAILED, Error: "one\ntwo\nthree"})}, nil},
			{"hello was removed", [][]*pb.Workload{downloading, {}}, nil},
			{"hello didn't change: it was changed again meanwhile", [][]*pb.Workload{downloading, unchanged}, nil},
			{"hello didn't change: it was changed again meanwhile", [][]*pb.Workload{unchanged, unchanged}, nil},
			{"how it ended isn't known: broken", [][]*pb.Workload{downloading}, connect.NewError(connect.CodeInternal, "broken")},
		} {
			if r, _, _ := run(stubWorkloads{watched: w.watched, err: w.err}); r.code != 1 || r.stderr != "homestead: "+w.says+"\n" {
				t.Errorf("workload %s = %v, want exit 1, saying %q", tc.command, r, w.says)
			}
		}
	}
}

// A byte-order mark before the version line is ignored: the file still
// replaces its container at that version, and the version line is not stored.
// A version line anywhere but first is refused before anything is sent.
func TestWorkloadAddVersionLinePlacement(t *testing.T) {
	w := stubWorkloads{listed: []*pb.Workload{{Name: "hello", Version: "v7", File: whoami}}}
	versioned := "# homestead: version v7\n" + whoami
	u, calls := workloadUser(t, w)
	r := u.succeeds(t, "", "workload", "add", definition(t, "hello.container", "\ufeff"+versioned))
	if want := "Replaced container hello.\n"; r.stdout != want {
		t.Errorf("workload add of a file with a BOM = %v, want stdout %q", r, want)
	}
	if want := fmt.Sprintf("Update hello v7 %q", whoami); calls.String() != want {
		t.Errorf("a BOM made the calls %q, want %q, the version line not stored", calls, want)
	}
	for what, file := range map[string]string{
		"a comment above the version line": "# a note\n" + versioned,
		"a second version line":            versioned + "# homestead: version v8\n",
	} {
		u, calls := workloadUser(t, w)
		r := u.run("", "workload", "add", definition(t, "hello.container", file))
		if r.code != 1 || !strings.Contains(r.stderr, "the version line must stay first") {
			t.Errorf("workload add with %s = %v, want exit 1 saying the version line must stay first", what, r)
		}
		if calls.String() != "" {
			t.Errorf("%s: calls = %q, want none sent", what, calls)
		}
	}
}

// A container that changed between the List and the Update is the user's to
// retry: the cluster's message reaches them as it is.
func TestWorkloadAddReportsAChangedContainer(t *testing.T) {
	u, _ := workloadUser(t, stubWorkloads{
		listed: []*pb.Workload{{Name: "hello", Version: "v7"}},
		err:    connect.NewError(connect.CodeAborted, "this container changed since you opened it"),
	})
	r := u.run("", "workload", "add", "--replace", definition(t, "hello.container", whoami))
	if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, "this container changed since you opened it") {
		t.Errorf("workload add = %v, want exit 1 with the cluster's message", r)
	}
}

// A file name that gives no container name is refused before anything is
// sent: the tool does not even connect.
func TestWorkloadAddRefusesBadFileName(t *testing.T) {
	u, calls := workloadUser(t, stubWorkloads{})
	for fileName, named := range map[string]string{"hello.txt": "hello.txt", "Hello.container": `"Hello"`} {
		r := u.run("", "workload", "add", definition(t, fileName, whoami))
		if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, named) {
			t.Errorf("workload add %s = %v, want exit 1, naming %s", fileName, r, named)
		}
	}
	if calls.String() != "" {
		t.Errorf("calls = %q, want none", calls)
	}
}

func TestWorkloadAddRefusesAMissingFile(t *testing.T) {
	u, calls := workloadUser(t, stubWorkloads{})
	r := u.run("", "workload", "add", filepath.Join(t.TempDir(), "hello.container"))
	if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, "hello.container") {
		t.Errorf("workload add of a missing file = %v, want exit 1, naming the file", r)
	}
	if calls.String() != "" {
		t.Errorf("calls = %q, want none", calls)
	}
}

// A container on every node counts the nodes it is assigned; one that runs
// a number of copies counts against that number, which may be more than its
// rows: a copy the cluster has no node for has no row.
func TestWorkloadList(t *testing.T) {
	var nodes []*pb.WorkloadOnNode
	for i := 1; i <= 7; i++ {
		on := &pb.WorkloadOnNode{NodeName: fmt.Sprintf("node-%d", i), State: pb.WorkloadState_WORKLOAD_STATE_RUNNING}
		if i == 4 {
			on.State, on.Detail = pb.WorkloadState_WORKLOAD_STATE_BLOCKED, "port 80 is in use"
		}
		nodes = append(nodes, on)
	}
	running := []*pb.WorkloadOnNode{{NodeName: "node-1", State: pb.WorkloadState_WORKLOAD_STATE_RUNNING}}
	u, _ := workloadUser(t, stubWorkloads{listed: []*pb.Workload{
		{Name: "whoami", Fields: &pb.WorkloadFields{Image: "traefik/whoami:v1.10", AllNodes: true}, Nodes: nodes},
		{Name: "agent", Fields: &pb.WorkloadFields{Image: "busybox", AllNodes: true}, Nodes: running},
		{Name: "db", Fields: &pb.WorkloadFields{Image: "postgres:17", Copies: 3}, Nodes: []*pb.WorkloadOnNode{
			{NodeName: "node-1", State: pb.WorkloadState_WORKLOAD_STATE_NO_REPORT},
			{NodeName: "node-2", State: pb.WorkloadState_WORKLOAD_STATE_OFFLINE},
		}},
		{Name: "cache", Fields: &pb.WorkloadFields{Image: "redis:7", Copies: 1}, Nodes: running},
		{Name: "off", Stopped: true, Fields: &pb.WorkloadFields{Image: "app", Copies: 1}, Nodes: []*pb.WorkloadOnNode{
			{NodeName: "node-1", State: pb.WorkloadState_WORKLOAD_STATE_STOPPED},
		}},
		{Name: "ending", Stopped: true, Fields: &pb.WorkloadFields{Image: "app", Copies: 1}, Nodes: running},
	}})
	r := u.succeeds(t, "", "workload", "list")
	want := "NAME    IMAGE                 NODES\n" +
		"whoami  traefik/whoami:v1.10  running on 6 of 7 nodes; node-4: blocked (port 80 is in use)\n" +
		"agent   busybox               running on 1 of 1 node\n" +
		"db      postgres:17           running 0 of 3 copies; node-1: no report; node-2: offline\n" +
		"cache   redis:7               running 1 of 1 copy\n" +
		"off     app                   stopped\n" +
		"ending  app                   stopping\n"
	if r.stdout != want {
		t.Errorf("workload list = %q, want %q", r.stdout, want)
	}
}

func TestWorkloadListWithNone(t *testing.T) {
	u, _ := workloadUser(t, stubWorkloads{})
	r := u.succeeds(t, "", "workload", "list")
	if want := "No containers.\n"; r.stdout != want {
		t.Errorf("workload list = %v, want stdout %q", r, want)
	}
}

func TestWorkloadStopStartRestart(t *testing.T) {
	for _, tc := range []struct{ command, done, call string }{
		{"stop", "Stopped container hello.\n", "Stop hello"},
		{"start", "Started container hello.\n", "Start hello"},
		{"restart", "Restarted container hello.\n", "Restart hello"},
	} {
		u, calls := workloadUser(t, stubWorkloads{})
		if r := u.succeeds(t, "", "workload", tc.command, "hello"); r.stdout != tc.done {
			t.Errorf("workload %s = %v, want stdout %q", tc.command, r, tc.done)
		}
		if calls.String() != tc.call {
			t.Errorf("workload %s made the calls %q, want %q", tc.command, calls, tc.call)
		}
	}
	u, _ := workloadUser(t, stubWorkloads{err: connect.NewError(connect.CodeFailedPrecondition, "hello is stopped")})
	if r := u.run("", "workload", "restart", "hello"); r.code != 1 || !strings.Contains(r.stderr, "hello is stopped") {
		t.Errorf("workload restart of a stopped container = %v, want exit 1 with the cluster's message", r)
	}
}

func TestWorkloadRemove(t *testing.T) {
	u, calls := workloadUser(t, stubWorkloads{})
	r := u.succeeds(t, "", "workload", "remove", "hello")
	if want := "Removed container hello.\n"; r.stdout != want {
		t.Errorf("workload remove = %v, want stdout %q", r, want)
	}
	if want := "Remove hello"; calls.String() != want {
		t.Errorf("calls = %q, want %q", calls, want)
	}
}
