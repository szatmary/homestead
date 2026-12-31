package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/release"
)

// stubWrites is the part of a stubCluster that takes changes: it says how
// they are answered, and keeps what was asked. It changes nothing else of the
// cluster.
type stubWrites struct {
	err         error    // what every change fails with, if anything
	unconfirmed bool     // Update of a node is written, not confirmed
	changed     []string // the containers Deploy changes
	tagsErr     error    // what RemoveOldTags alone fails with
	notFound    []string // the images that RemoveOld and RemoveOldTags don't find

	mu      sync.Mutex
	queued  *pb.RecipeBuild             // what Build queues; nil for the recipe's last build
	build   buildHandler                // Build, once the build is queued; nil sends the build events
	older   buildHandler                // all of Build's answer, if set
	listing func(context.Context) error // what List of the recipes waits for and fails with, if set
	called  []string                    // the procedures called, in order
	asked   []proto.Message             // the requests of the changes, in order
}

// buildHandler answers a call of Build.
type buildHandler func(ctx context.Context, stream pbconnect.RecipesServiceBuildServerStream) error

// answerBuilds has h answer the calls of Build from now on: one that was left
// may still be starting.
func (w *stubWrites) answerBuilds(h buildHandler) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.build = h
}

// queues has Build queue build from now on, or, with nil, the recipe's last.
func (w *stubWrites) queues(build *pb.RecipeBuild) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.queued = build
}

// answerAsOlder has h give all of Build's answer from now on, as an older
// leader does; nil ends that.
func (w *stubWrites) answerAsOlder(h buildHandler) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.older = h
}

// recorded is api, with the procedures called kept.
func (w *stubWrites) recorded(api http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		w.called = append(w.called, r.URL.Path)
		w.mu.Unlock()
		api.ServeHTTP(rw, r)
	})
}

// take keeps req, a change asked for, and returns what it fails with.
func (w *stubWrites) take(req proto.Message) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asked = append(w.asked, req)
	return w.err
}

// taken returns the procedures called and the changes asked for since the
// last taken.
func (w *stubWrites) taken() (called []string, asked []proto.Message) {
	w.mu.Lock()
	defer w.mu.Unlock()
	called, asked = w.called, w.asked
	w.called, w.asked = nil, nil
	return called, asked
}

type stubFolders struct {
	*stubCluster
	pbconnect.UnimplementedNetworkFoldersServiceHandler
}

func (s stubFolders) Save(_ context.Context, req *pb.NetworkFoldersServiceSaveRequest) (*pb.NetworkFoldersServiceSaveResponse, error) {
	id := req.GetId()
	if id == "" {
		id = "66666666-6666-4666-8666-666666666666"
	}
	return &pb.NetworkFoldersServiceSaveResponse{Id: id}, s.writes.take(req)
}

// Update answers with the folder of the view as it would be changed.
func (s stubFolders) Update(_ context.Context, req *pb.NetworkFoldersServiceUpdateRequest) (*pb.NetworkFoldersServiceUpdateResponse, error) {
	now := proto.CloneOf(s.view.GetNetworkFolders()[0])
	if req.Name != nil {
		now.Name = req.GetName()
	}
	return &pb.NetworkFoldersServiceUpdateResponse{NetworkFolder: now}, s.writes.take(req)
}

func (s stubFolders) Remove(_ context.Context, req *pb.NetworkFoldersServiceRemoveRequest) (*pb.NetworkFoldersServiceRemoveResponse, error) {
	return &pb.NetworkFoldersServiceRemoveResponse{}, s.writes.take(req)
}

func (s stubNodes) Update(_ context.Context, req *pb.NodesServiceUpdateRequest) (*pb.NodesServiceUpdateResponse, error) {
	return &pb.NodesServiceUpdateResponse{Confirmed: !s.writes.unconfirmed}, s.writes.take(req)
}

func (s stubNodes) ShareDevice(_ context.Context, req *pb.NodesServiceShareDeviceRequest) (*pb.NodesServiceShareDeviceResponse, error) {
	return &pb.NodesServiceShareDeviceResponse{}, s.writes.take(req)
}

func (s stubNodes) UnshareDevice(_ context.Context, req *pb.NodesServiceUnshareDeviceRequest) (*pb.NodesServiceUnshareDeviceResponse, error) {
	return &pb.NodesServiceUnshareDeviceResponse{}, s.writes.take(req)
}

func (s stubImages) RemoveOld(_ context.Context, req *pb.ImagesServiceRemoveOldRequest) (*pb.ImagesServiceRemoveOldResponse, error) {
	return &pb.ImagesServiceRemoveOldResponse{NotFound: s.writes.notFound}, s.writes.take(req)
}

func (s stubImages) RemoveOldTags(_ context.Context, req *pb.ImagesServiceRemoveOldTagsRequest) (*pb.ImagesServiceRemoveOldTagsResponse, error) {
	return &pb.ImagesServiceRemoveOldTagsResponse{NotFound: s.writes.notFound}, errors.Join(s.writes.take(req), s.writes.tagsErr)
}

// checked refuses a file as the API does (internal/api/workloads.go).
func checked(name, file string) ([]*pb.WorkloadProblem, error) {
	_, err := quadlet.Check(name, []byte(file))
	if err == nil {
		err = quadlet.Allow([]byte(file))
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	var ignored []*pb.WorkloadProblem
	for _, p := range quadlet.Ignored([]byte(file)) {
		ignored = append(ignored, &pb.WorkloadProblem{Line: uint32(p.Line), Message: p.Message})
	}
	return ignored, nil
}

func (s stubWorkloads) Create(_ context.Context, req *pb.WorkloadsServiceCreateRequest) (*pb.WorkloadsServiceCreateResponse, error) {
	if err := s.writes.take(req); err != nil {
		return nil, err
	}
	ignored, err := checked(req.GetName(), req.GetSource().GetFile())
	return &pb.WorkloadsServiceCreateResponse{Version: "v1", Ignored: ignored}, err
}

func (s stubWorkloads) Update(_ context.Context, req *pb.WorkloadsServiceUpdateRequest) (*pb.WorkloadsServiceUpdateResponse, error) {
	if err := s.writes.take(req); err != nil {
		return nil, err
	}
	ignored, err := checked(req.GetName(), req.GetSource().GetFile())
	return &pb.WorkloadsServiceUpdateResponse{Version: "v8", Ignored: ignored}, err
}

func (s stubWorkloads) Remove(_ context.Context, req *pb.WorkloadsServiceRemoveRequest) (*pb.WorkloadsServiceRemoveResponse, error) {
	return &pb.WorkloadsServiceRemoveResponse{}, s.writes.take(req)
}

func (s stubWorkloads) Stop(_ context.Context, req *pb.WorkloadsServiceStopRequest) (*pb.WorkloadsServiceStopResponse, error) {
	return &pb.WorkloadsServiceStopResponse{}, s.writes.take(req)
}

func (s stubWorkloads) Start(_ context.Context, req *pb.WorkloadsServiceStartRequest) (*pb.WorkloadsServiceStartResponse, error) {
	return &pb.WorkloadsServiceStartResponse{}, s.writes.take(req)
}

func (s stubWorkloads) Restart(_ context.Context, req *pb.WorkloadsServiceRestartRequest) (*pb.WorkloadsServiceRestartResponse, error) {
	return &pb.WorkloadsServiceRestartResponse{}, s.writes.take(req)
}

func (s stubWorkloads) UpdateImage(_ context.Context, req *pb.WorkloadsServiceUpdateImageRequest) (*pb.WorkloadsServiceUpdateImageResponse, error) {
	return &pb.WorkloadsServiceUpdateImageResponse{Image: "registry.example/app1@sha256:22"}, s.writes.take(req)
}

func (s stubWorkloads) GoBack(_ context.Context, req *pb.WorkloadsServiceGoBackRequest) (*pb.WorkloadsServiceGoBackResponse, error) {
	return &pb.WorkloadsServiceGoBackResponse{Image: "registry.example/app1@sha256:00"}, s.writes.take(req)
}

func (s stubWorkloads) Move(_ context.Context, req *pb.WorkloadsServiceMoveRequest) (*pb.WorkloadsServiceMoveResponse, error) {
	return &pb.WorkloadsServiceMoveResponse{}, s.writes.take(req)
}

func (s stubRecipes) Build(ctx context.Context, req *pb.RecipesServiceBuildRequest, stream pbconnect.RecipesServiceBuildServerStream) error {
	if err := s.writes.take(req); err != nil {
		return err
	}
	s.writes.mu.Lock()
	build, queued, older := s.writes.build, s.writes.queued, s.writes.older
	s.writes.mu.Unlock()
	if older != nil {
		return older(ctx, stream)
	}
	if queued == nil {
		queued = s.recipes[0].GetLastBuild()
	}
	if err := stream.Send(&pb.BuildEvent{Event: &pb.BuildEvent_Queued{Queued: queued}}); err != nil {
		return err
	}
	if build != nil {
		return build(ctx, stream)
	}
	for _, e := range s.build {
		if err := stream.Send(e); err != nil {
			return err
		}
	}
	return nil
}

func (s stubRecipes) SetSource(_ context.Context, req *pb.RecipesServiceSetSourceRequest) (*pb.RecipesServiceSetSourceResponse, error) {
	return &pb.RecipesServiceSetSourceResponse{}, s.writes.take(req)
}

func (s stubRecipes) Cancel(_ context.Context, req *pb.RecipesServiceCancelRequest) (*pb.RecipesServiceCancelResponse, error) {
	return &pb.RecipesServiceCancelResponse{}, s.writes.take(req)
}

func (s stubRecipes) Deploy(_ context.Context, req *pb.RecipesServiceDeployRequest) (*pb.RecipesServiceDeployResponse, error) {
	return &pb.RecipesServiceDeployResponse{Containers: s.writes.changed}, s.writes.take(req)
}

func (s stubJobs) Set(_ context.Context, req *pb.JobsServiceSetRequest) (*pb.JobsServiceSetResponse, error) {
	return &pb.JobsServiceSetResponse{Job: s.jobs[0]}, s.writes.take(req)
}

func (s stubJobs) Remove(_ context.Context, req *pb.JobsServiceRemoveRequest) (*pb.JobsServiceRemoveResponse, error) {
	return &pb.JobsServiceRemoveResponse{}, s.writes.take(req)
}

func (s stubJobs) Pause(_ context.Context, req *pb.JobsServicePauseRequest) (*pb.JobsServicePauseResponse, error) {
	return &pb.JobsServicePauseResponse{Job: s.jobs[1]}, s.writes.take(req)
}

func (s stubJobs) Resume(_ context.Context, req *pb.JobsServiceResumeRequest) (*pb.JobsServiceResumeResponse, error) {
	return &pb.JobsServiceResumeResponse{Job: s.jobs[0]}, s.writes.take(req)
}

func (s stubJobs) Run(_ context.Context, req *pb.JobsServiceRunRequest) (*pb.JobsServiceRunResponse, error) {
	return &pb.JobsServiceRunResponse{Job: s.jobs[0]}, s.writes.take(req)
}

func (s stubUpdates) Check(_ context.Context, req *pb.UpdatesServiceCheckRequest) (*pb.UpdatesServiceCheckResponse, error) {
	return &pb.UpdatesServiceCheckResponse{Status: s.update}, s.writes.take(req)
}

// Start refuses a version as the API does (internal/api/updates.go).
func (s stubUpdates) Start(_ context.Context, req *pb.UpdatesServiceStartRequest) (*pb.UpdatesServiceStartResponse, error) {
	if req.GetVersion() != "" {
		if err := release.CheckVersion(req.GetVersion()); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
	}
	return &pb.UpdatesServiceStartResponse{Status: s.update}, s.writes.take(req)
}

func (s stubUpdates) Stop(_ context.Context, req *pb.UpdatesServiceStopRequest) (*pb.UpdatesServiceStopResponse, error) {
	return &pb.UpdatesServiceStopResponse{Status: s.update}, s.writes.take(req)
}

// shortProcedures returns procedures as Service/Method, sorted, each once.
func shortProcedures(procedures []string) []string {
	var short []string
	for _, p := range procedures {
		short = append(short, strings.TrimPrefix(p, "/homestead.v1."))
	}
	slices.Sort(short)
	return slices.Compact(short)
}
