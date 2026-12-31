package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/quadlet"
)

// readCalls are a call of each read tool that the stub cluster answers.
var readCalls = map[string]map[string]any{
	"list_nodes":           {},
	"list_containers":      {},
	"get_container":        {"name": "app1"},
	"container_logs":       {"name": "app1"},
	"check_container_file": {"file": appFile},
	"list_network_folders": {},
	"list_secrets":         {},
	"list_images":          {},
	"list_old_images":      {},
	"check_images":         {},
	"list_jobs":            {},
	"list_recipes":         {},
	"list_recipe_files":    {"name": "team/app"},
	"read_recipe_file":     {"name": "team/app", "path": "Containerfile"},
	"build_log":            {"name": "team/app"},
	"get_update":           {},
}

// TestServerSaysWhatItIs checks what a client learns as it connects, and the
// hints of each tool.
func TestServerSaysWhatItIs(t *testing.T) {
	for _, access := range []Access{ReadOnly, ReadWrite} {
		s := newStubCluster().connected(t, access, time.Minute)
		is := s.InitializeResult()
		if is.ServerInfo.Name != "homestead" || is.ServerInfo.Version != "v0.0.0-test" {
			t.Errorf("the server is %+v", is.ServerInfo)
		}
		if n := len(is.Instructions); n == 0 || n >= 2000 {
			t.Errorf("the instructions have %d characters, want fewer than 2000", n)
		}
		if got := strings.Contains(is.Instructions, "only reads"); got != (access == ReadOnly) {
			t.Errorf("access %v: the instructions say that the server only reads: %v", access, got)
		}
		if got := jsonOf(is.Capabilities); got != `{"tools":{}}` {
			t.Errorf("the capabilities are %s, want tools alone", got)
		}
		tools, err := s.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var reading []string
		for _, tool := range tools.Tools {
			a := tool.Annotations
			if a == nil || a.DestructiveHint == nil || a.OpenWorldHint == nil {
				t.Errorf("%s leaves a hint to its default: %+v", tool.Name, a)
				continue
			}
			if a.ReadOnlyHint {
				reading = append(reading, tool.Name)
				if *a.DestructiveHint || !a.IdempotentHint {
					t.Errorf("%s reads, and its hints are %s", tool.Name, jsonOf(a))
				}
			} else if access == ReadOnly {
				t.Errorf("a read-only server offers %s", tool.Name)
			}
		}
		for name := range readCalls {
			if !slices.Contains(reading, name) {
				t.Errorf("access %v: no read tool %s is offered", access, name)
			}
		}
		if len(reading) != len(readCalls) {
			t.Errorf("the read tools are %v: give each a call in readCalls", reading)
		}
	}
}

// TestNoAnswerShowsAValue calls every read tool on a cluster that stores
// values of variables: no result holds one, nor a null.
func TestNoAnswerShowsAValue(t *testing.T) {
	s := newStubCluster().connected(t, ReadOnly, time.Minute)
	for tool, args := range readCalls {
		whole, isError, text := s.call(t, tool, args)
		if isError {
			t.Errorf("%s = %s", tool, whole)
		}
		if strings.Contains(whole, value) {
			t.Errorf("%s shows a value: %s", tool, whole)
		}
		if strings.Contains(whole, "null") {
			t.Errorf("%s gives a null: %s", tool, whole)
		}
		if strings.Contains(text, `\u003c`) {
			t.Errorf("%s escapes its text: %s", tool, text)
		}
	}
	// Files with something wrong at a value.
	const image = "[Container]\nImage=registry.example/app1:1\n"
	for _, lines := range []string{
		"Environment=A=my s3cret\n", "Environment=\"A=s3cret\n", "Environment=\"A=my\ns3cret\"\n", "Environment=A=s3cret\\q\n",
		"[Service]\nEnvironment=A=s3cret\n", "[Other]\nEnvironment=A=s3cret\n", "[Install]\nEnvironment=A=s3cret\n",
	} {
		whole, isError, _ := s.call(t, "check_container_file", map[string]any{"file": image + lines})
		if isError || strings.Contains(whole, value) || strings.Contains(whole, "null") {
			t.Errorf("check_container_file of %q = %s", lines, whole)
		}
	}
	// A file that is no text.
	for _, file := range []any{[]string{"Environment=A=s3cret"}, map[string]any{"Environment": "A=s3cret"}} {
		got := s.fails(t, "check_container_file", map[string]any{"file": file})
		wantIn(t, "a file that is no text", got, "file must be one text")
		if strings.Contains(got, value) {
			t.Errorf("the error shows a value: %s", got)
		}
	}
	// A stored file that can't be read.
	broken := newStubCluster()
	broken.view.Workloads[0].File = "[Container]\nEnvironment=\"A=s3cret\n"
	got := broken.connected(t, ReadOnly, time.Minute).fails(t, "get_container", map[string]any{"name": "app1"})
	wantIn(t, "get_container", got, "line 2")
	if strings.Contains(got, value) {
		t.Errorf("the error shows a value: %s", got)
	}
}

func TestListNodes(t *testing.T) {
	s := newStubCluster().connected(t, ReadOnly, time.Minute)
	out := answer[listNodesOut](t, s, "list_nodes", nil)
	if len(out.Nodes) != 4 || out.Truncated != "" {
		t.Fatalf("list_nodes = %+v", out)
	}
	if out.Note != readNote {
		t.Errorf("the note is %q", out.Note)
	}
	want := `{"name":"node-a","id":"` + idA + `","state":"approved","connected":true,"leader":true,"system":"linux/arm64 13","cpu":"4 cores, 12% used","memory":"1G of 4G used",` +
		`"disks":["/: 25G of 100G used","/data: 2T"],"builds_images":true,"problems":[{"check":"Ports","found":"1024","fix":"sudo homestead fix"}],` +
		`"devices":[{"share":"radio","kind":"usb","name":"Radio","path":"usb1/1-1","used_by":["app1"]},{"kind":"tv tuner","name":"Tuner","path":"usb1/1-2"},{"share":"gone","note":"waiting for the device"}]}`
	if got := jsonOf(out.Nodes[0]); got != want {
		t.Errorf("node-a = %s\nwant     %s", got, want)
	}
	if out.Nodes[1].LastHeard != "2026-01-02T03:04:05Z" || out.Nodes[3].State != "pending" {
		t.Errorf("the others = %+v", out.Nodes[1:])
	}
	for _, by := range []string{"node-b", idB} {
		if out := answer[listNodesOut](t, s, "list_nodes", map[string]any{"node": by}); len(out.Nodes) != 1 || out.Nodes[0].ID != idB {
			t.Errorf("list_nodes of %s = %+v", by, out)
		}
	}
	wantIn(t, "an ambiguous name", s.fails(t, "list_nodes", map[string]any{"node": "twin"}), `2 nodes are called "twin": give the ID of one, of `+idTwin1+", "+idTwin2)
	wantIn(t, "an unknown name", s.fails(t, "list_nodes", map[string]any{"node": "node-c"}), `no node is called "node-c": there are node-a, node-b, twin, twin`)
}

// TestListNodesTrustsNoNode reads what nodes say of themselves: one that
// waits for approval says nothing in its own words but its name, and what
// the others say is cleaned and short.
func TestListNodesTrustsNoNode(t *testing.T) {
	c := newStubCluster()
	long := "\x1b[1mfact\u202e\n" + strings.Repeat("y", 5000)
	facts := &pb.NodeFacts{Os: long, OsVersion: long, Arch: long, Cores: 4, CpuModel: long, GpuModel: long, MemTotalBytes: 4e9, Disks: []*pb.NodeDisk{{Mount: long, TotalBytes: 1e9}}}
	checks := []*pb.DoctorCheck{{Name: long, Found: long, Fix: long, Containers: []string{long}}}
	device := &pb.NodeDevice{Device: &pb.Device{Name: long, Path: long}, Note: long}
	c.nodes = []*pb.Node{
		{Id: idA, Name: "node\u202e-a", State: pb.NodeState_NODE_STATE_APPROVED, Facts: facts, Checks: checks, Devices: []*pb.NodeDevice{device}},
		{Id: idB, Name: "node\u202e-b", State: pb.NodeState_NODE_STATE_PENDING, Facts: facts, Checks: checks, Devices: []*pb.NodeDevice{device}},
	}
	out := answer[listNodesOut](t, c.connected(t, ReadOnly, time.Minute), "list_nodes", nil)
	if len(out.Nodes) != 2 {
		t.Fatalf("list_nodes = %+v", out)
	}
	n := out.Nodes[0]
	texts := map[string]string{"system": n.System, "cpu": n.CPU, "gpu": n.GPU, "disk": n.Disks[0], "check": n.Problems[0].Check, "found": n.Problems[0].Found, "fix": n.Problems[0].Fix, "container": n.Problems[0].Containers[0],
		"device": n.Devices[0].Name, "path": n.Devices[0].Path, "note": n.Devices[0].Note}
	for what, got := range texts {
		if !strings.Contains(got, "fact<U+202E> yyy") || strings.ContainsAny(got, "\x1b\u202e\n") || len(got) > 1600 {
			t.Errorf("%s = %q", what, got)
		}
	}
	want := `{"name":"node<U+202E>-b","id":"` + idB + `","state":"pending","connected":false,"leader":false,"cpu":"4 cores","memory":"4G","disks":[],"builds_images":false,"problems":[],"devices":[]}`
	if got := jsonOf(out.Nodes[1]); got != want {
		t.Errorf("a pending node = %s\nwant             %s", got, want)
	}
}

func TestListNodesSaysWhatIsUnhealthy(t *testing.T) {
	c := newStubCluster()
	c.nodes[0].Skewed, c.nodes[1].MissingDataKey = true, true
	_, _, text := c.connected(t, ReadOnly, time.Minute).call(t, "list_nodes", nil)
	for _, want := range []string{`"clock_skewed":true`, `"missing_data_key":true`} {
		if strings.Count(text, want) != 1 {
			t.Errorf("list_nodes = %s, want one %s", text, want)
		}
	}
}

func TestContainers(t *testing.T) {
	s := newStubCluster().connected(t, ReadOnly, time.Minute)
	list := answer[listContainersOut](t, s, "list_containers", nil).Containers
	if len(list) != 3 || list[0].Nodes[0].State != "running" || list[0].Nodes[0].Links[0] != "http://hub1.local:8080/" || list[0].Unplaced != nil {
		t.Errorf("list_containers = %+v", list)
	}
	if len(list[1].Unplaced) != 1 || list[1].Unplaced[0].Reason != "no build for arm64" || !list[2].Stopped || list[2].ImageNote == "" {
		t.Errorf("those that run nowhere = %+v", list[1:])
	}

	out := answer[getContainerOut](t, s, "get_container", map[string]any{"name": "app1"})
	if out.File != shownFile || out.Version != "v7" || len(out.Unplaced) != 1 || out.Copies[0] != (copyRow{"/data", "node-a", "in sync"}) || !slices.Equal(out.Ignored, []string{"After= is ignored"}) {
		t.Errorf("get_container = %+v", out)
	}
	if out.RunningImage != "registry.example/app1@sha256:11" || !out.CanGoBack || out.ImageChange != "failed: node-a: no space left" {
		t.Errorf("get_container gives the image %q, can go back: %v, and the change %q", out.RunningImage, out.CanGoBack, out.ImageChange)
	}
	if out := answer[getContainerOut](t, s, "get_container", map[string]any{"name": "app2"}); out.RunningImage != "" || out.CanGoBack || out.ImageChange != "downloading" {
		t.Errorf("get_container of one being updated = %+v", out)
	}
	if back, err := quadlet.RestoreEnvironment([]byte(out.File), []byte(appFile)); err != nil || string(back) != appFile {
		t.Errorf("the file shown comes back as %q, %v", back, err)
	}
	wantIn(t, "an unknown container", s.fails(t, "get_container", map[string]any{"name": "app9"}), `no container is called "app9"`)
}

// TestGetContainerGivesTheWholeFile reads a file longer than an answer's
// limit: one cut short would lose the rest once sent back.
func TestGetContainerGivesTheWholeFile(t *testing.T) {
	c := newStubCluster()
	file := "[Container]\nImage=registry.example/app1:1\n" + strings.Repeat("# a comment\n", 5000)
	c.view.Workloads[0].File = file
	if out := answer[getContainerOut](t, c.connected(t, ReadOnly, time.Minute), "get_container", map[string]any{"name": "app1"}); out.File != file {
		t.Errorf("the file has %d bytes, want %d", len(out.File), len(file))
	}
}

// TestGetContainerTellsOfInvisibleCharacters reads a file that holds some:
// it is shown as it is, to be sent back so, and the answer says so.
func TestGetContainerTellsOfInvisibleCharacters(t *testing.T) {
	c := newStubCluster()
	s := c.connected(t, ReadOnly, time.Minute)
	args := map[string]any{"name": "app1"}
	if out := answer[getContainerOut](t, s, "get_container", args); out.FileNote != "" {
		t.Errorf("a plain file has the note %q", out.FileNote)
	}
	file := "[Container]\r\nImage=registry.example/app1:1\n# a\u202eb\u202e \u0645\u200c\u0645\nExec=a\u200bb\u009b\n"
	c.view.Workloads[0].File = file
	out := answer[getContainerOut](t, s, "get_container", args)
	if out.File != file {
		t.Errorf("the file is %q, want it as it is", out.File)
	}
	wantIn(t, "the note", out.FileNote, "U+202E on line 3, U+009B on line 4, U+200B on line 4;")
	c.view.Workloads[0].File = file + strings.Repeat("#\u200b\n", 100)
	out = answer[getContainerOut](t, s, "get_container", args)
	if wantIn(t, "a long note", out.FileNote, "and more"); len(out.FileNote) > 500 {
		t.Errorf("the note has %d characters", len(out.FileNote))
	}
}

func TestCheckContainerFile(t *testing.T) {
	s := newStubCluster().connected(t, ReadOnly, time.Minute)
	check := func(file string) checkFileOut {
		return answer[checkFileOut](t, s, "check_container_file", map[string]any{"file": file})
	}
	if out := check(shownFile); !out.OK || len(out.Ignored) != 1 || out.Ignored[0].Line != 2 {
		t.Errorf("a good file = %+v", out)
	}
	if out := check("[Container]\nPodmanArgs=--privileged\nImage=registry.example/app1:1\n"); out.OK || len(out.LeftOut) != 1 || out.LeftOut[0].Line != 2 {
		t.Errorf("a refused line = %+v", out)
	}
	if out := check("[Container]\n"); out.OK || len(out.Problems) != 1 {
		t.Errorf("no image = %+v", out)
	}
}

// logOf returns a Logs that gives n lines of text, a second apart, all from
// node-a, in messages of 500.
func logOf(n int, text string) func(*pb.WorkloadsServiceLogsRequest) ([]*pb.WorkloadsServiceLogsResponse, error) {
	start := at("2026-01-01T00:00:00Z").AsTime()
	return func(req *pb.WorkloadsServiceLogsRequest) (messages []*pb.WorkloadsServiceLogsResponse, err error) {
		var lines []*pb.LogLine
		for i := max(0, n-int(req.GetTail())); i < n; i++ {
			lines = append(lines, &pb.LogLine{Text: fmt.Sprintf("%d %s", i, text), Time: at(start.Add(time.Duration(i) * time.Second).Format(time.RFC3339)), NodeId: idA})
		}
		for chunk := range slices.Chunk(lines, 500) {
			messages = append(messages, &pb.WorkloadsServiceLogsResponse{Lines: chunk})
		}
		return messages, nil
	}
}

func TestContainerLogs(t *testing.T) {
	c := newStubCluster()
	s := c.connected(t, ReadOnly, time.Minute)
	out := answer[containerLogsOut](t, s, "container_logs", map[string]any{"name": "app1"})
	want := `{"note":"` + readNote + `","lines":[{"time":"2026-01-02T03:04:05.123Z","node":"node-a","text":"red <b>"},{"node":"node-a","event":"the container was started again"}],"more":true,"before":"2026-01-02T03:04:05.123456789Z"}`
	if got := jsonOf(out); got != want {
		t.Errorf("container_logs = %s\nwant             %s", got, want)
	}

	// What is asked for reaches the API.
	var asked *pb.WorkloadsServiceLogsRequest
	c.logs = func(req *pb.WorkloadsServiceLogsRequest) ([]*pb.WorkloadsServiceLogsResponse, error) {
		asked = req
		return []*pb.WorkloadsServiceLogsResponse{{}}, nil
	}
	out = answer[containerLogsOut](t, s, "container_logs", map[string]any{"name": "app1", "node": "node-b", "lines": 7, "before": out.Before})
	if asked.GetName() != "app1" || asked.GetNodeId() != idB || asked.GetTail() != 7 || asked.GetFollow() || when(asked.GetBefore()) != "2026-01-02T03:04:05Z" || asked.GetBefore().GetNanos() != 123456789 {
		t.Errorf("the API was asked for %v", asked)
	}
	if len(out.Lines) != 0 || out.More || out.Before != "" {
		t.Errorf("no lines = %+v", out)
	}

	// More than a message's worth, whole.
	c.logs = logOf(2000, "x")
	if out = answer[containerLogsOut](t, s, "container_logs", map[string]any{"name": "app1", "lines": 501}); len(out.Lines) != 501 || out.Lines[500].Text != "1999 x" || out.More || out.Truncated != "" {
		t.Errorf("501 lines = %d lines, %+v", len(out.Lines), out)
	}

	// The newest are kept of what is too long, and before goes on from them.
	c.view.Workloads[0].Fields.KeepLogs = true
	c.logs = logOf(2000, strings.Repeat("y", 200))
	whole, _, _ := s.call(t, "container_logs", map[string]any{"name": "app1", "lines": 1000})
	out = answer[containerLogsOut](t, s, "container_logs", map[string]any{"name": "app1", "lines": 1000})
	if n := len(out.Lines); n < 100 || n >= 1000 || !strings.HasPrefix(out.Lines[n-1].Text, "1999 ") || !out.More || !strings.HasPrefix(out.Before, out.Lines[0].Time[:19]) {
		t.Errorf("a long log = %d lines, more %v, before %s", n, out.More, out.Before)
	}
	wantIn(t, "truncated", out.Truncated, "Only the newest")
	if len(whole) > 3*resultLimit { // the text and the structure, each escaped
		t.Errorf("the result has %d characters", len(whole))
	}

	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"name": "app1", "lines": 1001}, "must be 1 to 1000"},
		{map[string]any{"name": "app1", "lines": -1}, "must be 1 to 1000"},
		{map[string]any{"name": "app1", "before": "noon"}, "must be a time"},
		{map[string]any{"name": "app1", "node": idTwin2}, "no approved node is called"},
	} {
		wantIn(t, fmt.Sprint(tc.args), s.fails(t, "container_logs", tc.args), tc.want)
	}
	c.logs = func(*pb.WorkloadsServiceLogsRequest) ([]*pb.WorkloadsServiceLogsResponse, error) {
		return []*pb.WorkloadsServiceLogsResponse{{}}, connect.NewError(connect.CodeNotFound, "app1 doesn't run on that node")
	}
	if got := s.fails(t, "container_logs", map[string]any{"name": "app1"}); got != "app1 doesn't run on that node" {
		t.Errorf("the API's error is told as %q", got)
	}
}

// TestLogsCutButNotKept cuts the lines of a container that keeps none: no
// call gives those cut, and the answer says so rather than offer before.
func TestLogsCutButNotKept(t *testing.T) {
	c := newStubCluster()
	c.logs = logOf(2000, strings.Repeat("y", 200))
	s := c.connected(t, ReadOnly, time.Minute)
	args := map[string]any{"name": "app1", "lines": 1000}
	out := answer[containerLogsOut](t, s, "container_logs", args)
	if out.More || out.Before != "" || len(out.Lines) < 100 {
		t.Errorf("%d lines, more %v, before %q", len(out.Lines), out.More, out.Before)
	}
	wantIn(t, "truncated", out.Truncated, "before can't give the others, as app1 doesn't keep its logs (KeepLogs=yes).")
	if strings.Contains(out.Truncated, "Give node") {
		t.Errorf("one node's lines are all there are, and truncated is %q", out.Truncated)
	}

	one := c.logs
	c.logs = func(req *pb.WorkloadsServiceLogsRequest) ([]*pb.WorkloadsServiceLogsResponse, error) {
		messages, err := one(req)
		messages[0].Lines[0].NodeId = idB
		return messages, err
	}
	wantIn(t, "truncated, of two nodes", answer[containerLogsOut](t, s, "container_logs", args).Truncated, "Give node to read one node's lines alone.")

	// Lines kept from before KeepLogs was turned off are read on with before.
	args["before"] = "2026-01-02T00:00:00Z"
	if out := answer[containerLogsOut](t, s, "container_logs", args); !out.More || out.Before == "" {
		t.Errorf("kept lines, cut: more %v, before %q", out.More, out.Before)
	}
}

// TestLogsCutWithinOneTime cuts a log between lines of one time: those kept
// of it go too, so that before skips none.
func TestLogsCutWithinOneTime(t *testing.T) {
	c := newStubCluster()
	c.view.Workloads[0].Fields.KeepLogs = true
	c.logs = func(*pb.WorkloadsServiceLogsRequest) ([]*pb.WorkloadsServiceLogsResponse, error) {
		var lines []*pb.LogLine
		for i := range 30 {
			second := "05"
			if i >= 25 {
				second = "06"
			}
			lines = append(lines, &pb.LogLine{Text: strings.Repeat("z", 4000), Time: at("2026-01-02T03:04:" + second + "Z"), NodeId: idA})
		}
		return []*pb.WorkloadsServiceLogsResponse{{Lines: lines}}, nil
	}
	out := answer[containerLogsOut](t, c.connected(t, ReadOnly, time.Minute), "container_logs", map[string]any{"name": "app1"})
	if len(out.Lines) != 5 || out.Before != "2026-01-02T03:04:06Z" || !out.More {
		t.Errorf("%d lines, before %s, more %v; want the 5 of :06", len(out.Lines), out.Before, out.More)
	}
}

func TestClusterLists(t *testing.T) {
	s := newStubCluster().connected(t, ReadOnly, time.Minute)
	for tool, want := range map[string]string{
		"list_network_folders": `{"network_folders":[{"name":"Media","id":"` + idFolder + `","node":"node-a","path":"/srv/media","read_only":true,"used_by":["app1"],"problems":["node-b: node-a is offline"]}]}`,
		"list_secrets":         `{"names":["app1/key"]}`,
		"list_images":          `{"images":[{"name":"team/app:2","size":"12M","pushed":"2026-01-02T03:04:05Z","used_by":[]}],"total_size":"5G","push_address":"hub1.local:7443","others":[{"name":"registry.example/app1:1","used_by":["app1"]}]}`,
		"list_old_images":      `{"nodes":[{"node":"node-a","images":[{"id":"0123abcd","names":[],"size":"300M","created":"2026-01-02T03:04:05Z"}]},{"node":"node-b","images":[],"error":"no answer"}],"registry":[],"registry_error":"the registry doesn't answer"}`,
		"check_images":         `{"checks":[{"container":"app1","image":"registry.example/app1:1","state":"update available","version":"1.0","new_version":"1.1"},{"container":"app2","image":"registry.example/app2:1","state":"unknown","error":"node-a: no answer"}]}`,
	} {
		if whole, _, text := s.call(t, tool, nil); text != want {
			t.Errorf("%s = %s\nwant %s", tool, whole, want)
		}
	}
}

func TestRecipes(t *testing.T) {
	c := newStubCluster()
	s := c.connected(t, ReadOnly, time.Minute)
	whole, _, _ := s.call(t, "list_recipes", nil)
	if strings.Contains(whole, "git-token") {
		t.Errorf("list_recipes shows a recipe's secret: %s", whole)
	}
	recipes := answer[listRecipesOut](t, s, "list_recipes", nil).Recipes
	if len(recipes) != 2 || recipes[0].LastBuild.State != "running" || recipes[1].LastBuild != nil || !recipes[1].External {
		t.Errorf("list_recipes = %+v", recipes)
	}
	files := answer[listRecipeFilesOut](t, s, "list_recipe_files", map[string]any{"name": "team/app"})
	if files.Commit != "abc123" || len(files.Files) != 1 || files.Files[0] != (recipeFileRow{"Containerfile", "1.2K"}) || files.Note != readNote {
		t.Errorf("list_recipe_files = %+v", files)
	}
	read := map[string]any{"name": "team/app", "path": "Containerfile"}
	if out := answer[readRecipeFileOut](t, s, "read_recipe_file", read); out.Text != "FROM scratch\n\tRUN x && y\n" || out.Note != readNote || out.Truncated != "" {
		t.Errorf("read_recipe_file = %+v", out)
	}
	// A long file is read on with offset, whole.
	long := strings.Repeat("é \"quoted\"\n", 9_000)
	c.file = &pb.RecipesServiceFileResponse{Content: &pb.RecipesServiceFileResponse_Text{Text: long}}
	var got string
	for calls := 1; ; calls++ {
		out := answer[readRecipeFileOut](t, s, "read_recipe_file", read)
		if n := len(jsonOf(out.Text)); n > resultLimit+2 {
			t.Errorf("a part has %d characters as JSON", n)
		}
		got += out.Text
		if out.NextOffset == 0 {
			if out.Truncated != "" || calls < 3 {
				t.Errorf("call %d is the last, and truncated is %q", calls, out.Truncated)
			}
			break
		}
		wantIn(t, "truncated", out.Truncated, fmt.Sprintf("of %d bytes", len(long)))
		read["offset"] = out.NextOffset
	}
	if got != long {
		t.Errorf("the parts have %d bytes, want the file's %d", len(got), len(long))
	}
	for _, offset := range []int{-1, 1, len(long) + 1} {
		read["offset"] = offset
		wantIn(t, "a wrong offset", s.fails(t, "read_recipe_file", read), "next_offset")
	}
	delete(read, "offset")
	c.file = &pb.RecipesServiceFileResponse{Content: &pb.RecipesServiceFileResponse_NotShown{NotShown: true}}
	wantIn(t, "a file not shown", s.fails(t, "read_recipe_file", read), "Containerfile can't be shown")
}

func TestBuildLog(t *testing.T) {
	c := newStubCluster()
	s := c.connected(t, ReadOnly, 300*time.Millisecond)
	args := map[string]any{"name": "team/app", "lines": 3}
	out := answer[buildLogOut](t, s, "build_log", args)
	if !slices.Equal(out.Lines, []string{"10%", "20%", "step 2"}) || out.Build.State != "built" || out.Build.Tag != "abc123" || out.Note != readNote || out.Truncated != "" {
		t.Errorf("an ended build = %+v", out)
	}

	// One that runs gives what came, and leaves the build running.
	c.build, c.building = c.build[:2], true
	out = answer[buildLogOut](t, s, "build_log", args)
	if !slices.Equal(out.Lines, []string{"10%", "20%", "step 2"}) || out.Build.State != "running" || out.Truncated != "" {
		t.Errorf("a running build = %+v", out)
	}
	// One that ended as the wait did.
	c.recipes[0].LastBuild.State = pb.RecipeBuild_STATE_BUILT
	wantIn(t, "truncated", answer[buildLogOut](t, s, "build_log", args).Truncated, "didn't come in time")

	c.building = false
	wantIn(t, "an answer with no end", s.fails(t, "build_log", args), "ended before the build did")
	c.err = connect.NewError(connect.CodeNotFound, "team/app was never built")
	if got := s.fails(t, "build_log", args); got != "team/app was never built" {
		t.Errorf("the API's error is told as %q", got)
	}
}

func TestErrors(t *testing.T) {
	c := newStubCluster()
	s := c.connected(t, ReadOnly, time.Minute)
	c.err = connect.NewError(connect.CodeUnavailable, "no leader is \x1b[1mknown")
	if got := s.fails(t, "list_nodes", nil); got != "no leader is known" {
		t.Errorf("the API's error is told as %q", got)
	}
	c.err = connect.NewError(connect.CodeUnauthenticated, "not authenticated")
	wantIn(t, "a refused token", s.fails(t, "list_nodes", nil), "a person has to log in again")
	if _, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: "create_token"}); err == nil {
		t.Error("a tool that doesn't exist was called")
	}
}

func TestLongListsAreCut(t *testing.T) {
	c := newStubCluster()
	c.secrets = nil
	for i := range 5000 {
		c.secrets = append(c.secrets, fmt.Sprintf("secret-%d", i))
	}
	out := answer[listSecretsOut](t, c.connected(t, ReadOnly, time.Minute), "list_secrets", nil)
	if n := len(out.Names); n < 1000 || len(jsonOf(out)) > resultLimit+200 || out.Truncated != fmt.Sprintf("Only the first %d of 5000 secrets fit in this answer.", n) {
		t.Errorf("5000 secrets = %d of them, %q", n, out.Truncated)
	}
}

// callerKey is the context key of a request's credential, as a node's
// handler would keep it.
type callerKey struct{}

// TestOneServerForManyCallers serves one Server over stateless HTTP, as a
// node does: each request's calls of the API carry that request's credential,
// which the connection takes from the context.
func TestOneServerForManyCallers(t *testing.T) {
	c := newStubCluster()
	api := c.handler()
	var mu sync.Mutex
	seen := map[string]int{}
	conn := connect.NewClient(connecthttp.NewTransport(http.DefaultClient, serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Header.Get("Authorization")]++
		mu.Unlock()
		api.ServeHTTP(w, r)
	}))), func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			info, ok := connect.CallInfoForClientContext(ctx)
			credential, has := ctx.Value(callerKey{}).(string)
			if !ok || !has {
				return nil, errors.New("the call has no credential")
			}
			info.RequestHeader().Set("Authorization", credential)
			return next(ctx, spec)
		}
	})
	m := New(conn, "v0.0.0-test", ReadOnly)
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return m }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	url := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, r.Header.Get("Authorization"))))
	}))

	var callers sync.WaitGroup
	for i := range 4 {
		callers.Go(func() {
			client := &http.Client{Transport: authorized(fmt.Sprintf("Bearer token-%d", i))}
			cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: url, HTTPClient: client, DisableStandaloneSSE: true}, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer cs.Close()
			for range 5 {
				if res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_secrets"}); err != nil || res.IsError {
					t.Errorf("list_secrets = %+v, %v", res, err)
				}
			}
		})
	}
	callers.Wait()
	for i := range 4 {
		if n := seen[fmt.Sprintf("Bearer token-%d", i)]; n != 5 {
			t.Errorf("the API saw %d calls of caller %d, want 5: %v", n, i, seen)
		}
	}
}

// authorized sends itself as the Authorization of each request.
type authorized string

func (a authorized) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", string(a))
	return http.DefaultTransport.RoundTrip(r)
}
