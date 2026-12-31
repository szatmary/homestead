package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/quadlet"
)

// The tests call the tools as an assistant's client does, through the SDK,
// against a cluster whose services are stubs on a loopback port.

// The IDs of the nodes and the network folder of the stub cluster.
const (
	idA      = "11111111-1111-4111-8111-111111111111"
	idB      = "22222222-2222-4222-8222-222222222222"
	idTwin1  = "33333333-3333-4333-8333-333333333333"
	idTwin2  = "44444444-4444-4444-8444-444444444444"
	idFolder = "55555555-5555-4555-8555-555555555555"
)

// stubCluster is a cluster whose services answer as its fields say.
type stubCluster struct {
	nodes []*pb.Node
	view  *pb.WorkloadsView
	logs  func(*pb.WorkloadsServiceLogsRequest) ([]*pb.WorkloadsServiceLogsResponse, error)

	secrets   []string
	images    *pb.ImagesServiceListResponse
	oldImages *pb.ImagesServiceListOldResponse
	checks    []*pb.ImageCheck
	jobs      []*pb.Job
	update    *pb.UpdateStatus

	recipes  []*pb.Recipe
	files    *pb.RecipesServiceFilesResponse
	file     *pb.RecipesServiceFileResponse
	build    []*pb.BuildEvent
	building bool  // Log sends build, and then waits for the caller to go away
	err      error // what every call fails with, if anything

	writes stubWrites
}

// The services share the names of methods, so each has a type of its own.
type (
	stubNodes struct {
		*stubCluster
		pbconnect.UnimplementedNodesServiceHandler
	}
	stubWorkloads struct {
		*stubCluster
		pbconnect.UnimplementedWorkloadsServiceHandler
	}
	stubSecrets struct {
		*stubCluster
		pbconnect.UnimplementedSecretsServiceHandler
	}
	stubImages struct {
		*stubCluster
		pbconnect.UnimplementedImagesServiceHandler
	}
	stubJobs struct {
		*stubCluster
		pbconnect.UnimplementedJobsServiceHandler
	}
	stubUpdates struct {
		*stubCluster
		pbconnect.UnimplementedUpdatesServiceHandler
	}
	stubRecipes struct {
		*stubCluster
		pbconnect.UnimplementedRecipesServiceHandler
	}
)

func (s stubNodes) List(context.Context, *pb.NodesServiceListRequest) (*pb.NodesServiceListResponse, error) {
	return &pb.NodesServiceListResponse{Nodes: s.nodes}, s.err
}

func (s stubWorkloads) List(context.Context, *pb.WorkloadsServiceListRequest) (*pb.WorkloadsServiceListResponse, error) {
	return &pb.WorkloadsServiceListResponse{View: s.view}, s.err
}

// FieldsFromFile answers as the API's does (internal/api/workloads.go).
func (s stubWorkloads) FieldsFromFile(_ context.Context, req *pb.WorkloadsServiceFieldsFromFileRequest) (*pb.WorkloadsServiceFieldsFromFileResponse, error) {
	messages := func(problems quadlet.Problems) (out []*pb.WorkloadProblem) {
		for _, p := range problems {
			out = append(out, &pb.WorkloadProblem{Line: uint32(p.Line), Message: p.Message})
		}
		return out
	}
	file, leftOut, err := quadlet.LeaveOut([]byte(req.GetFile()))
	if problems, ok := errors.AsType[quadlet.Problems](err); ok {
		return &pb.WorkloadsServiceFieldsFromFileResponse{Problems: messages(problems)}, nil
	}
	if err != nil {
		return nil, err
	}
	fields, settings, err := quadlet.FieldsFromFile(file)
	if err != nil {
		return nil, err
	}
	resp := &pb.WorkloadsServiceFieldsFromFileResponse{Fields: &pb.WorkloadFields{Image: fields.Image}, Ignored: messages(quadlet.Ignored(file)), LeftOut: messages(leftOut), File: string(file)}
	for _, e := range fields.Environment {
		resp.Fields.Environment = append(resp.Fields.Environment, &pb.WorkloadEnv{Key: e.Key, Value: e.Value, Secret: e.Secret})
	}
	for _, f := range fields.SecretFiles {
		resp.Fields.SecretFiles = append(resp.Fields.SecretFiles, &pb.WorkloadSecretFile{Path: f.Path, Secret: f.Secret, Mode: f.Mode})
	}
	for _, f := range settings {
		resp.FileOnly = append(resp.FileOnly, &pb.WorkloadSetting{Line: uint32(f.Line), Section: f.Section, Key: f.Key, Value: f.Value})
	}
	return resp, nil
}

func (s stubWorkloads) Logs(_ context.Context, req *pb.WorkloadsServiceLogsRequest, stream pbconnect.WorkloadsServiceLogsServerStream) error {
	messages, err := s.logs(req)
	for _, m := range messages {
		if err := stream.Send(m); err != nil {
			return err
		}
	}
	return err
}

func (s stubSecrets) ListNames(context.Context, *pb.SecretsServiceListNamesRequest) (*pb.SecretsServiceListNamesResponse, error) {
	return &pb.SecretsServiceListNamesResponse{Names: s.secrets}, s.err
}

func (s stubImages) List(context.Context, *pb.ImagesServiceListRequest) (*pb.ImagesServiceListResponse, error) {
	return s.images, s.err
}

func (s stubImages) ListOld(context.Context, *pb.ImagesServiceListOldRequest) (*pb.ImagesServiceListOldResponse, error) {
	return s.oldImages, s.err
}

func (s stubImages) Check(context.Context, *pb.ImagesServiceCheckRequest) (*pb.ImagesServiceCheckResponse, error) {
	return &pb.ImagesServiceCheckResponse{Checks: s.checks}, s.err
}

func (s stubRecipes) List(ctx context.Context, _ *pb.RecipesServiceListRequest) (*pb.RecipesServiceListResponse, error) {
	s.writes.mu.Lock()
	listing := s.writes.listing
	s.writes.mu.Unlock()
	if listing != nil {
		if err := listing(ctx); err != nil {
			return nil, err
		}
	}
	return &pb.RecipesServiceListResponse{Recipes: s.recipes}, s.err
}

func (s stubRecipes) Files(context.Context, *pb.RecipesServiceFilesRequest) (*pb.RecipesServiceFilesResponse, error) {
	return s.files, s.err
}

func (s stubRecipes) File(context.Context, *pb.RecipesServiceFileRequest) (*pb.RecipesServiceFileResponse, error) {
	return s.file, s.err
}

func (s stubRecipes) Log(ctx context.Context, _ *pb.RecipesServiceLogRequest, stream pbconnect.RecipesServiceLogServerStream) error {
	// All read before the first Send: a caller that has gone away doesn't
	// wait for the rest, and its test may change them.
	build, building, err := s.build, s.building, s.err
	if err != nil {
		return err
	}
	for _, e := range build {
		if err := stream.Send(e); err != nil {
			return err
		}
	}
	if building {
		<-ctx.Done()
		return connect.NewError(connect.CodeCanceled, "the caller went away")
	}
	return nil
}

func (s stubJobs) List(context.Context, *pb.JobsServiceListRequest) (*pb.JobsServiceListResponse, error) {
	return &pb.JobsServiceListResponse{Jobs: s.jobs}, s.err
}

func (s stubUpdates) Status(context.Context, *pb.UpdatesServiceStatusRequest) (*pb.UpdatesServiceStatusResponse, error) {
	return &pb.UpdatesServiceStatusResponse{Status: s.update}, s.err
}

// handler serves s's API.
func (s *stubCluster) handler() http.Handler {
	rpc := connect.NewServer()
	pbconnect.RegisterNodesServiceHandler(rpc, stubNodes{stubCluster: s})
	pbconnect.RegisterWorkloadsServiceHandler(rpc, stubWorkloads{stubCluster: s})
	pbconnect.RegisterSecretsServiceHandler(rpc, stubSecrets{stubCluster: s})
	pbconnect.RegisterJobsServiceHandler(rpc, stubJobs{stubCluster: s})
	pbconnect.RegisterUpdatesServiceHandler(rpc, stubUpdates{stubCluster: s})
	pbconnect.RegisterImagesServiceHandler(rpc, stubImages{stubCluster: s})
	pbconnect.RegisterRecipesServiceHandler(rpc, stubRecipes{stubCluster: s})
	pbconnect.RegisterNetworkFoldersServiceHandler(rpc, stubFolders{stubCluster: s})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	return s.writes.recorded(mux)
}

// serve serves h on a loopback port until the test ends, and returns its
// URL.
func serve(t *testing.T, h http.Handler) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

// session is an assistant's session with a server of the tools.
type session struct{ *mcp.ClientSession }

// connected returns a session with a server that offers the tools of access
// over s's API. Its build_log and build_recipe wait for wait.
func (s *stubCluster) connected(t *testing.T, access Access, wait time.Duration) session {
	t.Helper()
	conn := connect.NewClient(connecthttp.NewTransport(http.DefaultClient, serve(t, s.handler())))
	toServer, toClient := mcp.NewInMemoryTransports()
	ss, err := newServer(conn, "v0.0.0-test", access, wait, wait).Connect(t.Context(), toServer, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(t.Context(), toClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(cs.Close(), ss.Wait()); err != nil {
			t.Error(err)
		}
	})
	return session{cs}
}

// call calls tool with args, and returns the whole result as JSON, whether
// it is an error, and its text.
func (s session) call(t *testing.T, tool string, args map[string]any) (whole string, isError bool, text string) {
	t.Helper()
	res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Content) != 1 {
		t.Fatalf("%s has %d contents, want 1: %s", tool, len(res.Content), b)
	}
	return string(b), res.IsError, res.Content[0].(*mcp.TextContent).Text
}

// answer calls tool, which must succeed, and reads its answer into out.
func answer[Out any](t *testing.T, s session, tool string, args map[string]any) Out {
	t.Helper()
	whole, isError, text := s.call(t, tool, args)
	if isError {
		t.Fatalf("%s = %s, want an answer", tool, whole)
	}
	var out Out
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%s: %v in %q", tool, err, text)
	}
	return out
}

// fails calls tool, which must fail, and returns its error's text.
func (s session) fails(t *testing.T, tool string, args map[string]any) string {
	t.Helper()
	whole, isError, text := s.call(t, tool, args)
	if !isError {
		t.Fatalf("%s = %s, want an error", tool, whole)
	}
	return text
}

// wantIn fails the test unless got holds want.
func wantIn(t *testing.T, what, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Errorf("%s = %q, want it to hold %q", what, got, want)
	}
}

func at(s string) *timestamppb.Timestamp {
	parsed, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return timestamppb.New(parsed)
}

// value is the start of every value of a variable that the stub cluster
// stores: no answer may hold it.
const value = "s3cr"

// appFile is the file of the stub cluster's container app1.
const appFile = `[Unit]
After=network.target

[Container]
Image=registry.example/app1:1
Environment="PASSWORD=s3cret \"one\"" TOKEN=s3cret-two EMPTY=
Environment=
Environment="LONG=s3cret \
  three"
# Environment="PASSWORD=s3cret old" \
#   TOKEN=s3cret-old
; Environment="s3cret
Exec=serve <all> & wait
`

// shownFile is appFile as get_container shows it.
const shownFile = `[Unit]
After=network.target

[Container]
Image=registry.example/app1:1
Environment=PASSWORD=<hidden> TOKEN=<hidden> EMPTY=<hidden>
Environment=
Environment=LONG=<hidden>
# Environment=PASSWORD=<hidden> TOKEN=<hidden>
; Environment=<hidden>
Exec=serve <all> & wait
`

// newStubCluster returns a cluster with some of everything.
func newStubCluster() *stubCluster {
	approved := pb.NodeState_NODE_STATE_APPROVED
	facts := &pb.NodeFacts{Os: "linux", OsVersion: "13", Arch: "arm64", Cores: 4, MemTotalBytes: 4e9, Disks: []*pb.NodeDisk{{Mount: "/", TotalBytes: 100e9}, {Mount: "/data", TotalBytes: 2e12}}}
	running := &pb.RecipeBuild{Commit: "abc123", Ref: "refs/heads/main", State: pb.RecipeBuild_STATE_RUNNING, Started: at("2026-01-02T03:04:05Z")}
	built := &pb.RecipeBuild{Commit: "abc123", Ref: "refs/heads/main", Tag: "abc123", State: pb.RecipeBuild_STATE_BUILT, Started: at("2026-01-02T03:04:05Z"), Finished: at("2026-01-02T03:05:05Z"), Platforms: []string{"linux/arm64"}}
	return &stubCluster{
		jobs: []*pb.Job{
			{Name: "check-images", Schedule: "0 4 * * *", Zone: "Europe/Paris", Procedure: "ImagesService/Check", NextRun: at("2026-01-03T03:00:00Z"),
				LastRun: &pb.JobRun{Due: at("2026-01-02T03:00:00Z"), Started: at("2026-01-02T03:00:00Z"), Finished: at("2026-01-02T03:00:05Z"), Result: pb.JobRun_RESULT_DONE, Detail: "3 image updates"}},
			{Name: "nightly", Schedule: "0 1 * * *", Zone: "UTC", Procedure: "WorkloadsService/Restart", Request: `{"name":"app1"}`, Paused: true},
		},
		update: &pb.UpdateStatus{
			Newest: "v0.2.0", Checked: at("2026-01-02T03:00:00Z"), Summary: "v0.2.0 stopped: node-b: disk full", Standing: "v0.2.0 stopped: node-b: disk full", Offer: "v0.2.0",
			Update: &pb.Update{Version: "v0.2.0", State: pb.UpdateState_UPDATE_STATE_STOPPED, Detail: "node-b: disk full", Started: at("2026-01-02T03:10:00Z"), Nodes: []*pb.UpdateNode{
				{NodeId: idB, Name: "node-b", State: pb.NodeUpdateState_NODE_UPDATE_STATE_FAILED, Detail: "disk full", Version: "v0.1.0", Summary: "failed: disk full"},
				{NodeId: idA, Name: "node-a", State: pb.NodeUpdateState_NODE_UPDATE_STATE_WAITING, Version: "v0.1.0", Summary: "waiting"},
			}},
		},
		nodes: []*pb.Node{
			{Id: idA, Name: "node-a", State: approved, Connected: true, Leader: true, Facts: facts, Builds: true,
				Usage: &pb.NodeUsage{CpuPercent: 12.4, MemUsedBytes: 1e9, Gpu: &pb.GpuUsage{}, Disks: []*pb.NodeDiskUsage{
					{Mount: "/", Reading: &pb.NodeDiskUsage_Measured{Measured: &pb.DiskMeasurement{UsedBytes: 25e9, TotalBytes: 100e9}}},
				}},
				Checks: []*pb.DoctorCheck{{Name: "Podman", Ok: true, Found: "5.4.2"}, {Name: "Ports", Found: "1024", Fix: "sudo homestead fix"}},
				Devices: []*pb.NodeDevice{
					{Device: &pb.Device{Kind: pb.DeviceKind_DEVICE_KIND_USB, Name: "Radio", Path: "usb1/1-1"}, Share: "radio", UsedBy: []string{"app1"}},
					{Device: &pb.Device{Kind: pb.DeviceKind_DEVICE_KIND_TV_TUNER, Name: "Tuner", Path: "usb1/1-2"}},
					{Device: &pb.Device{Kind: pb.DeviceKind_DEVICE_KIND_OTHER, Name: "Disk", Path: "usb1/1-3", Refused: "a disk"}, Note: "can't be used in containers: a disk"},
					{Share: "gone", Note: "waiting for the device"},
				}},
			{Id: idB, Name: "node-b", State: approved, Facts: facts, LastHeard: at("2026-01-02T03:04:05Z")},
			{Id: idTwin1, Name: "twin", State: approved, Facts: facts},
			{Id: idTwin2, Name: "twin", State: pb.NodeState_NODE_STATE_PENDING, Facts: facts, JoinCode: "123456"},
		},
		view: &pb.WorkloadsView{
			Workloads: []*pb.Workload{
				{Name: "app1", Version: "v7", File: appFile, RunningImage: "registry.example/app1@sha256:11", CanGoBack: true,
					ImageChange:   &pb.ImageChange{State: pb.ImageChange_STATE_FAILED, Error: "node-a: no space left"},
					Fields:        &pb.WorkloadFields{Image: "registry.example/app1:1", Environment: []*pb.WorkloadEnv{{Key: "PASSWORD", Value: `s3cret "one"`}, {Key: "TOKEN", Value: "s3cret-two"}}},
					FileOnly:      []*pb.WorkloadSetting{{Line: 6, Section: "Container", Key: "Environment", Value: "TOKEN=s3cret-two"}},
					PlatformsRead: at("2026-01-02T03:04:05Z"),
					Nodes: []*pb.WorkloadOnNode{{NodeId: idA, NodeName: "node-a", State: pb.WorkloadState_WORKLOAD_STATE_RUNNING, RunningSince: at("2026-01-02T03:04:05Z"), Restarts: 2,
						Links: []*pb.WorkloadLink{{Url: "http://hub1.local:8080/", Label: ":8080"}}}},
					Unplaced:      []*pb.WorkloadUnplaced{{NodeId: idB, NodeName: "node-b", Reason: "not needed"}},
					Ignored:       []*pb.WorkloadProblem{{Line: 2, Message: "After= is ignored"}},
					ClusterCopies: []*pb.ClusterCopy{{NodeId: idA, NodeName: "node-a", Folder: "/data", State: pb.ClusterCopyState_CLUSTER_COPY_STATE_IN_SYNC}}},
				{Name: "app2", Version: "v1", File: "[Container]\nImage=registry.example/app2:1\n", ImageChange: &pb.ImageChange{State: pb.ImageChange_STATE_DOWNLOADING}, Fields: &pb.WorkloadFields{Image: "registry.example/app2:1"},
					PlatformsRead: at("2026-01-02T03:04:05Z"), Unplaced: []*pb.WorkloadUnplaced{{NodeId: idA, NodeName: "node-a", Reason: "no build for arm64"}}},
				{Name: "app3", Fields: &pb.WorkloadFields{Image: "registry.example/app3:1"}, Stopped: true},
			},
			NetworkFolders: []*pb.NetworkFolder{{Id: idFolder, Name: "Media", NodeId: idA, NodeName: "node-a", Path: "/srv/media", ReadOnly: true, UsedBy: []string{"app1"},
				Problems: []*pb.NetworkFolderProblem{{NodeId: idB, NodeName: "node-b", Problem: "node-a is offline"}}}},
		},
		logs: func(*pb.WorkloadsServiceLogsRequest) ([]*pb.WorkloadsServiceLogsResponse, error) {
			return []*pb.WorkloadsServiceLogsResponse{{Lines: []*pb.LogLine{
				{Source: pb.LogSource_LOG_SOURCE_APP, Time: at("2026-01-02T03:04:05.123456789Z"), Text: "\x1b[31mred\x1b[0m <b>", NodeId: idA},
				{Mark: pb.LogMark_LOG_MARK_RESTARTED, NodeId: idA},
			}, More: true}}, nil
		},
		secrets: []string{"app1/key"},
		images: &pb.ImagesServiceListResponse{TotalBytes: 5e9, PushAddress: "hub1.local:7443",
			Images: []*pb.Image{{Repository: "team/app", Tag: "2", SizeBytes: 12e6, PushedAt: at("2026-01-02T03:04:05Z")}},
			Others: []*pb.OtherImage{{Name: "registry.example/app1:1", UsedBy: []string{"app1"}}}},
		oldImages: &pb.ImagesServiceListOldResponse{
			Nodes:         []*pb.NodeOldImages{{NodeId: idA, NodeName: "node-a", Images: []*pb.OldImage{{Id: "0123abcd", SizeBytes: 3e8, CreatedAt: at("2026-01-02T03:04:05Z")}}}, {NodeId: idB, NodeName: "node-b", Error: "no answer"}},
			RegistryError: "the registry doesn't answer",
		},
		checks: []*pb.ImageCheck{
			{Container: "app1", Image: "registry.example/app1:1", State: pb.ImageCheck_STATE_UPDATE_AVAILABLE, Version: "1.0", NewVersion: "1.1"},
			{Container: "app2", Image: "registry.example/app2:1", State: pb.ImageCheck_STATE_UNKNOWN, Error: "node-a: no\x1b[0m answer"},
		},
		recipes: []*pb.Recipe{{Name: "team/app", Url: "ssh://hub1.local/team/app", LastBuild: running}, {Name: "team/new", Url: "https://git.example/new", External: true, Secret: "git-token"}},
		files:   &pb.RecipesServiceFilesResponse{Commit: "abc123", Files: []*pb.RecipeFile{{Path: "Containerfile", Size: 1200}}},
		file:    &pb.RecipesServiceFileResponse{Content: &pb.RecipesServiceFileResponse_Text{Text: "FROM scratch\r\n\tRUN x && y\n"}},
		build: []*pb.BuildEvent{
			{Event: &pb.BuildEvent_Output{Output: []byte("step 1\n10%\r20%\r\n\x1b]0;title\x07step")}},
			{Event: &pb.BuildEvent_Output{Output: []byte(" 2\n")}},
			{Event: &pb.BuildEvent_Build{Build: built}},
		},
	}
}
