package api

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/workload"
)

// workloadsService is WorkloadsService: the containers the cluster runs
// (spec §6.6). It reads the store, and an image's registry for the folders
// it names; a worker, which holds no store, forwards every call
// (Forwarder).
type workloadsService struct {
	node Node
	auth *auth.Service // authenticates a Watch's caller again as it wakes
	// dataDirs are the directories where Homestead keeps its own files, which
	// a container may not mount (quadlet.Allow).
	dataDirs []string
	// imageFolders reads the folders an image names (Config.ImageFolders).
	imageFolders func(ctx context.Context, image string) ([]string, error)
}

// Create stores the container's definition, only if no container has the
// name: the check and the write are one step under the node's write lock.
func (s workloadsService) Create(_ context.Context, req *pb.WorkloadsServiceCreateRequest) (*pb.WorkloadsServiceCreateResponse, error) {
	name := req.GetName()
	if err := quadlet.CheckName(name); err != nil {
		return nil, badName(err)
	}
	file, err := fileOf(req.GetSource(), nil)
	if err != nil {
		return nil, err
	}
	value, remote, err := s.valueOf(name, file, s.node.Clock().Now())
	if err != nil {
		return nil, err
	}
	stamp, err := s.node.WriteIf(store.Key{Kind: store.KindWorkload, ID: name}, value, func(_ store.Record, ok bool) error {
		if ok {
			return connect.Errorf(connect.CodeAlreadyExists, "a container called %s exists", name)
		}
		return s.sharesExist(remote)
	})
	if err != nil {
		return nil, err
	}
	return &pb.WorkloadsServiceCreateResponse{Version: versionOf(stamp), Ignored: problemMessages(quadlet.Ignored(file))}, nil
}

// Update replaces the container's definition, only if the container is
// still at the version the caller read: the check and the write are one step
// under the node's write lock. A definition given as fields edits the stored
// file, which the version names, so that what the fields do not name stays.
// An Update without a version is refused: it names no read to check.
func (s workloadsService) Update(_ context.Context, req *pb.WorkloadsServiceUpdateRequest) (*pb.WorkloadsServiceUpdateResponse, error) {
	if req.GetVersion() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "version is required")
	}
	name := req.GetName()
	w, ok, err := records.WorkloadNamed(s.node.Store(), name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, noContainer(name)
	}
	if versionOf(w.Stamp) != req.GetVersion() {
		return nil, errChanged
	}
	file, err := fileOf(req.GetSource(), w.Rec.GetFile())
	if err != nil {
		return nil, err
	}
	value, remote, err := s.valueOf(name, file, w.Created)
	if err != nil {
		return nil, err
	}
	stamp, err := s.node.WriteIf(store.Key{Kind: store.KindWorkload, ID: name}, value, func(current store.Record, ok bool) error {
		switch {
		case !ok:
			return noContainer(name)
		case versionOf(current.Stamp) != req.GetVersion():
			return errChanged
		}
		return s.sharesExist(remote)
	})
	if err != nil {
		return nil, err
	}
	return &pb.WorkloadsServiceUpdateResponse{Version: versionOf(stamp), Ignored: problemMessages(quadlet.Ignored(file))}, nil
}

// valueOf returns the value of the record of the container name, created at
// created, whose definition is file, and the definition's Remote folders,
// whose shares the write checks (sharesExist). A definition that breaks a
// rule, or whose Nodes= names a node that is no APPROVED member, or one that
// isn't Linux for a Synced folder, which only the storage-client of a Linux
// node keeps, or whose Device= names no share, or that uses a key or value
// quadlet.Allow refuses, is InvalidArgument. The node and device checks are
// made here, as the container is saved, and not by records.Check: a node a
// container names may be removed later, and a device unshared, and the
// record must still be accepted from the other nodes then.
func (s workloadsService) valueOf(name string, file []byte, created time.Time) ([]byte, []quadlet.Remote, error) {
	def, err := quadlet.Check(name, file)
	if err != nil {
		return nil, nil, badDefinition(err)
	}
	if err := quadlet.Allow(file, s.dataDirs...); err != nil {
		return nil, nil, badDefinition(err)
	}
	// The node list is read before WriteIf, so a node removed in that window
	// passes; that is fine, as a later removal never makes a stored record invalid.
	nodes, err := records.Nodes(s.node.Store())
	if err != nil {
		return nil, nil, err
	}
	for _, id := range def.Placement.Nodes {
		i := slices.IndexFunc(nodes, func(n *pb.NodeRecord) bool {
			return n.GetState() == pb.NodeState_NODE_STATE_APPROVED && n.GetId() == id.String()
		})
		switch {
		case i < 0:
			return nil, nil, connect.Errorf(connect.CodeInvalidArgument, "no approved node has the ID %s", id)
		case len(def.Synced) > 0 && nodes[i].GetFacts().GetOs() != "linux":
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, "Synced needs Linux nodes")
		}
	}
	for _, share := range def.Devices {
		_, ok, err := s.node.Store().Get(store.Key{Kind: store.KindDevice, ID: share})
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			return nil, nil, connect.Errorf(connect.CodeInvalidArgument, "no device named %s", share)
		}
	}
	value, err := records.WorkloadValue(name, file, created)
	if err != nil {
		return nil, nil, badDefinition(err)
	}
	return value, def.Remote, nil
}

// sharesExist returns InvalidArgument if a folder of remote names no share.
// It is checked with the write, under the node's write lock, as a share's
// Remove checks that no container uses it: no container is saved naming a
// share removed meanwhile.
func (s workloadsService) sharesExist(remote []quadlet.Remote) error {
	for _, r := range remote {
		_, ok, err := s.node.Store().Get(records.ShareKey(r.Share))
		if err != nil {
			return err
		}
		if !ok {
			return connect.Errorf(connect.CodeInvalidArgument, "Remote=%s: no share has the ID %s", r, r.Share)
		}
	}
	return nil
}

// errChanged is an Update at a version the container has left.
var errChanged = connect.NewError(connect.CodeAborted, "this container changed since you opened it")

// noContainer is the error of a call that names a container that does not
// exist.
func noContainer(name string) error {
	return connect.Errorf(connect.CodeNotFound, "no container is called %s", name)
}

// Remove deletes the container's record, only if the container exists: the
// check and the delete are one step under the node's write lock. Its Local
// folders stay; with delete_data, they are marked for deletion on every node
// (an erase record of the container's creation). The mark is written first:
// no node then sees a container made again under the name without it, and
// takes the folders it deletes. If the container then can't be deleted, the
// mark is taken back.
func (s workloadsService) Remove(_ context.Context, req *pb.WorkloadsServiceRemoveRequest) (*pb.WorkloadsServiceRemoveResponse, error) {
	name := req.GetName()
	key := store.Key{Kind: store.KindWorkload, ID: name}
	if !req.GetDeleteData() {
		if err := s.node.DeleteIf(key, func(_ store.Record, ok bool) error {
			if !ok {
				return noContainer(name)
			}
			return nil
		}); err != nil {
			return nil, err
		}
		return &pb.WorkloadsServiceRemoveResponse{}, nil
	}
	w, ok, err := records.WorkloadNamed(s.node.Store(), name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, noContainer(name)
	}
	mark := records.EraseKey(name, w.Created)
	value, err := records.EraseValue(w.Created)
	if err == nil {
		err = s.node.Write(mark, value)
	}
	if err != nil {
		return nil, fmt.Errorf("container %s is not removed: its folders can't be marked for deletion: %w", name, err)
	}
	err = s.node.DeleteIf(key, func(current store.Record, ok bool) error {
		if !ok {
			return noContainer(name)
		}
		now, err := records.CheckedWorkload(current)
		if err != nil {
			return err
		}
		if !now.Created.Equal(w.Created) {
			return errChanged
		}
		return nil
	})
	if err != nil {
		if undo := s.node.Delete(mark); undo != nil {
			return nil, errors.Join(err, fmt.Errorf("container %s's folders stay marked for deletion: %w", name, undo))
		}
		return nil, err
	}
	return &pb.WorkloadsServiceRemoveResponse{}, nil
}

// Move takes the copy of a container with Failover=stay off its node, which
// is disconnected, to another node (Node.MoveCopy). A node_id that is not a
// node ID, in canonical form, is InvalidArgument.
func (s workloadsService) Move(ctx context.Context, req *pb.WorkloadsServiceMoveRequest) (*pb.WorkloadsServiceMoveResponse, error) {
	from, err := uuid.Parse(req.GetNodeId())
	if err != nil || from.String() != req.GetNodeId() {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "node_id %q is not a node ID", req.GetNodeId())
	}
	if err := s.node.MoveCopy(ctx, req.GetName(), from); err != nil {
		return nil, err
	}
	return &pb.WorkloadsServiceMoveResponse{}, nil
}

// FieldsFromFile reads the fields out of the file, without the lines
// Homestead refuses (quadlet.LeaveOut): the answer lists them, and gives the
// file they leave, which its fields and the lines Homestead ignores are of.
// Problems with the file are part of the answer.
func (s workloadsService) FieldsFromFile(_ context.Context, req *pb.WorkloadsServiceFieldsFromFileRequest) (*pb.WorkloadsServiceFieldsFromFileResponse, error) {
	file, leftOut, err := quadlet.LeaveOut([]byte(req.GetFile()), s.dataDirs...)
	if problems, ok := problemsOf(err); ok {
		return &pb.WorkloadsServiceFieldsFromFileResponse{Problems: problems}, nil
	} else if err != nil {
		return nil, err
	}
	f, settings, err := quadlet.FieldsFromFile(file)
	if err != nil {
		return nil, fmt.Errorf("api: quadlet.LeaveOut gave a file that quadlet.FieldsFromFile cannot read: %w", err)
	}
	resp := &pb.WorkloadsServiceFieldsFromFileResponse{
		Fields:   fieldsMessage(f),
		FileOnly: settingsOf(settings),
		Ignored:  problemMessages(quadlet.Ignored(file)),
		LeftOut:  problemMessages(leftOut),
	}
	if len(leftOut) > 0 {
		resp.File = string(file)
	}
	return resp, nil
}

// FileFromFields makes the file for the fields, editing current_file if one
// is given; problems with the fields, or with the file, are part of the
// answer.
func (workloadsService) FileFromFields(_ context.Context, req *pb.WorkloadsServiceFileFromFieldsRequest) (*pb.WorkloadsServiceFileFromFieldsResponse, error) {
	file, err := fileFromFields(req.GetFields(), currentOf(req.GetCurrentFile()))
	if problems, ok := problemsOf(err); ok {
		return &pb.WorkloadsServiceFileFromFieldsResponse{Problems: problems}, nil
	} else if err != nil {
		return nil, err
	}
	return &pb.WorkloadsServiceFileFromFieldsResponse{File: string(file), Ignored: problemMessages(quadlet.Ignored(file))}, nil
}

// ImageFolders reads the folders the image's configuration names from its
// registry.
func (s workloadsService) ImageFolders(ctx context.Context, req *pb.WorkloadsServiceImageFoldersRequest) (*pb.WorkloadsServiceImageFoldersResponse, error) {
	if err := registry.CheckReference(req.GetImage()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	}
	paths, err := s.imageFolders(ctx, req.GetImage())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error()).WithCause(err)
	}
	return &pb.WorkloadsServiceImageFoldersResponse{Paths: paths}, nil
}

// List returns the containers as this node sees them.
func (s workloadsService) List(context.Context, *pb.WorkloadsServiceListRequest) (*pb.WorkloadsServiceListResponse, error) {
	v, err := s.view()
	if err != nil {
		return nil, err
	}
	return &pb.WorkloadsServiceListResponse{View: v}, nil
}

// Watch sends the containers as they stand, then the whole view again each
// time it differs from the last one sent, until the call ends. It wakes as
// a record of a kind in workloadWakes is stored, and every
// membership.Interval, which brings the states the nodes report; woken, it
// authenticates the call's credential again before it reads the view, as
// NodesService.Watch does, and ends as it does.
func (s workloadsService) Watch(ctx context.Context, _ *pb.WorkloadsServiceWatchRequest, stream pbconnect.WorkloadsServiceWatchServerStream) error {
	wake, stop := newWaiter(s.node, workloadWakes, false)
	defer stop()
	var sent *pb.WorkloadsView
	for {
		v, err := s.view()
		if err != nil {
			return err
		}
		if sent == nil || !proto.Equal(sent, v) {
			if err := stream.Send(&pb.WorkloadsServiceWatchResponse{View: v}); err != nil {
				return err
			}
			sent = v
		}
		if woken, err := wake.wait(ctx); !woken || err != nil {
			return err
		}
		if err := authorize(ctx, s.auth, pbconnect.WorkloadsServiceWatchProcedure); err != nil {
			return err
		}
	}
}

// workloadWakes holds the kinds of record whose change wakes WorkloadsService
// Watch: the containers, where they are assigned, which node owns their
// Synced folders, the nodes it lists them on, the shares, and the tokens and
// sessions that its caller's credential names.
var workloadWakes = map[store.Kind]bool{
	store.KindWorkload:   true,
	store.KindAssignment: true,
	store.KindSynced:     true,
	store.KindNode:       true,
	store.KindShare:      true,
	store.KindToken:      true,
	store.KindSession:    true,
}

// view returns every container, as this node sees them now: the definitions
// and the leader's assignments from its store, and the state of each copy on
// its assigned nodes from this node's own report and the latest heartbeats of
// the others, and of each node's copy of its Synced folders (copiesOf); and
// every share, with the problems the same reports give.
func (s workloadsService) view() (*pb.WorkloadsView, error) {
	st, table := s.node.Store(), s.node.Table()
	nodeList, err := records.Nodes(st)
	if err != nil {
		return nil, err
	}
	nodes := make(map[string]*pb.NodeRecord, len(nodeList))
	for _, rec := range nodeList {
		nodes[rec.GetId()] = rec
	}
	self := s.node.SelfReport()
	reports := nodeReports{self: s.node.ID(), reported: map[uuid.UUID][]workload.Status{s.node.ID(): self.Workloads}}
	problems := shareProblems{}
	problems.add(nodes, s.node.ID(), self.Shares)
	for _, p := range table.Connected() {
		reports.reported[p.From] = p.Workloads
		problems.add(nodes, p.From, p.Shares)
	}

	ws, err := records.Workloads(st)
	if err != nil {
		return nil, err
	}
	assignments, err := records.Assignments(st)
	if err != nil {
		return nil, err
	}
	copies, err := s.newCopySight(nodeList)
	if err != nil {
		return nil, err
	}
	view := &pb.WorkloadsView{}
	for _, w := range ws {
		out, err := workloadOf(w)
		if err != nil {
			return nil, err
		}
		// A container the leader has not placed yet has no assignment.
		if i := slices.IndexFunc(assignments, func(a records.Assignment) bool { return a.Name == w.Name }); i >= 0 {
			if err := showAssignment(out, assignments[i], nodes, reports); err != nil {
				return nil, err
			}
		}
		out.Synced = copies.copiesOf(w.Name, out.GetFields(), nodes)
		view.Workloads = append(view.Workloads, out)
	}
	if view.Shares, err = sharesView(st, ws, nodes, problems); err != nil {
		return nil, err
	}
	return view, nil
}

// showAssignment adds to out, the container as the API reports it, what the
// leader's assignment a says: the rows of its assigned nodes, the reasons for
// the others, its spares if the record has them, each ordered as the Nodes
// list is (nodeOrder), and the image's platforms. nodes holds every node
// record by id.
//
// A node that is no longer APPROVED is left out of the rows, the reasons and
// the spares.
// That is expected: a removal is stored at once, and the leader drops the node
// from the assignment in its next pass, a moment later. A node with no record
// at all is a bug, since records of nodes are never deleted: an error.
func showAssignment(out *pb.Workload, a records.Assignment, nodes map[string]*pb.NodeRecord, reports nodeReports) error {
	approved := func(id string) (*pb.NodeRecord, bool, error) {
		rec, ok := nodes[id]
		if !ok {
			return nil, false, fmt.Errorf("api: the assignment of container %s names node %s, which has no record", a.Name, id)
		}
		return rec, rec.GetState() == pb.NodeState_NODE_STATE_APPROVED, nil
	}
	stay := out.GetFields().GetFailover() == pb.Failover_FAILOVER_STAY
	for _, id := range a.Rec.GetNodes() {
		rec, ok, err := approved(id)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		on, err := reports.onNode(rec, a.Name)
		if err != nil {
			return err
		}
		if stay && on.State == pb.WorkloadState_WORKLOAD_STATE_OFFLINE {
			on.Detail = "waiting for " + rec.GetName()
		}
		out.Nodes = append(out.Nodes, on)
	}
	for _, u := range a.Rec.GetUnplaced() {
		rec, ok, err := approved(u.GetNodeId())
		if err != nil {
			return err
		}
		if ok {
			out.Unplaced = append(out.Unplaced, &pb.WorkloadUnplaced{NodeId: u.GetNodeId(), NodeName: rec.GetName(), Reason: u.GetReason()})
		}
	}
	slices.SortFunc(out.Nodes, func(x, y *pb.WorkloadOnNode) int {
		return nodeOrder(x.GetNodeName(), x.GetNodeId(), y.GetNodeName(), y.GetNodeId())
	})
	slices.SortFunc(out.Unplaced, func(x, y *pb.WorkloadUnplaced) int {
		return nodeOrder(x.GetNodeName(), x.GetNodeId(), y.GetNodeName(), y.GetNodeId())
	})
	if spares := a.Rec.GetSpares(); spares != nil {
		out.Spares = &pb.WorkloadSpares{}
		for _, id := range spares.GetIds() {
			rec, ok, err := approved(id)
			if err != nil {
				return err
			}
			if ok {
				out.Spares.Nodes = append(out.Spares.Nodes, &pb.WorkloadSpare{NodeId: id, NodeName: rec.GetName()})
			}
		}
		slices.SortFunc(out.Spares.Nodes, func(x, y *pb.WorkloadSpare) int {
			return nodeOrder(x.GetNodeName(), x.GetNodeId(), y.GetNodeName(), y.GetNodeId())
		})
	}
	for _, p := range a.Rec.GetPlatforms() {
		out.Platforms = append(out.Platforms, &pb.WorkloadPlatform{Os: p.GetOs(), Arch: p.GetArch(), Variant: p.GetVariant()})
	}
	out.PlatformsError = a.Rec.GetPlatformsError()
	out.PlatformsRead = a.Rec.GetPlatformsRead()
	out.RemovedNodes = a.Rec.GetRemovedNodes()
	return nil
}

// workloadOf returns w, a stored container, as the API reports it, with no
// nodes. A stored file passed records.Check, so quadlet reads it: that it
// does not is a bug, and an error naming the container.
func workloadOf(w records.Workload) (*pb.Workload, error) {
	f, settings, err := quadlet.FieldsFromFile(w.Rec.GetFile())
	if err != nil {
		return nil, fmt.Errorf("api: the stored file of container %s, which records.Check passed, cannot be read: %w", w.Name, err)
	}
	return &pb.Workload{
		Name:      w.Name,
		Version:   versionOf(w.Stamp),
		File:      string(w.Rec.GetFile()),
		Fields:    fieldsMessage(f),
		FileOnly:  settingsOf(settings),
		OpenPorts: openPortsOf(f.Ports),
		Ignored:   problemMessages(quadlet.Ignored(w.Rec.GetFile())),
	}, nil
}

// openPortsOf returns the host ports of the TCP ports in ports, sorted and
// without duplicates.
func openPortsOf(ports []quadlet.Port) []uint32 {
	var open []uint32
	for _, p := range ports {
		if p.Protocol == "tcp" {
			open = append(open, uint32(p.Host))
		}
	}
	slices.Sort(open)
	return slices.Compact(open)
}

// nodeReports is what the nodes say of their containers at one moment.
type nodeReports struct {
	self uuid.UUID
	// reported holds the statuses of the nodes that are connected, and this
	// node's own, by node id.
	reported map[uuid.UUID][]workload.Status
}

// onNode returns how the node whose record is rec runs the container called
// name: its status, or NO_REPORT if the node reports none, or OFFLINE if it
// is not connected. A state that no node reports is an error: membership
// checks every heartbeat's.
func (r nodeReports) onNode(rec *pb.NodeRecord, name string) (*pb.WorkloadOnNode, error) {
	out := &pb.WorkloadOnNode{NodeId: rec.GetId(), NodeName: rec.GetName(), Hostname: rec.GetHostname()}
	statuses, connected := r.reported[uuid.MustParse(rec.GetId())]
	if !connected {
		out.State = pb.WorkloadState_WORKLOAD_STATE_OFFLINE
		return out, nil
	}
	i := slices.IndexFunc(statuses, func(s workload.Status) bool { return s.Name == name })
	if i < 0 {
		out.State = pb.WorkloadState_WORKLOAD_STATE_NO_REPORT
		return out, nil
	}
	st := statuses[i]
	var err error
	if out.State, err = membership.EncodeWorkloadState(st.State); err != nil {
		return nil, fmt.Errorf("api: container %s on node %s: %w", name, rec.GetName(), err)
	}
	out.Detail = st.Detail
	out.Restarts = uint32(st.Restarts)
	if !st.RunningSince.IsZero() {
		out.RunningSince = timestamppb.New(st.RunningSince)
	}
	if !st.NextStart.IsZero() {
		out.NextStart = timestamppb.New(st.NextStart)
	}
	return out, nil
}

// versionOf returns the version of the container whose record has the stamp
// s: opaque to callers, and equal for equal stamps.
func versionOf(s hlc.Stamp) string {
	return fmt.Sprintf("%d.%d.%s", s.Wall, s.Counter, s.Node)
}

// fileOf returns the file that source defines: the file as it was given, or
// the file of its fields, which edits current when it is not nil. A source
// that is neither is InvalidArgument.
func fileOf(source *pb.WorkloadSource, current []byte) ([]byte, error) {
	switch s := source.GetSource().(type) {
	case *pb.WorkloadSource_File:
		return []byte(s.File), nil
	case *pb.WorkloadSource_Fields:
		file, err := fileFromFields(s.Fields, current)
		if err != nil {
			return nil, badDefinition(err)
		}
		return file, nil
	}
	return nil, connect.Errorf(connect.CodeInvalidArgument, "api: a container is defined by its fields or by its file, and the request gives neither")
}

// currentOf returns the file that FileFromFields edits: none for an empty
// current_file, which a proto3 string cannot tell from an absent one.
func currentOf(file string) []byte {
	if file == "" {
		return nil
	}
	return []byte(file)
}

// badDefinition returns err, an error of quadlet or records.WorkloadValue
// for a definition, as InvalidArgument if it is the user's: Problems, which
// it lists, or a name quadlet.CheckName refuses (the caller checks names
// first, and passes that error here). Any other error is a bug, and is
// returned as it is: Internal.
func badDefinition(err error) error {
	if _, ok := errors.AsType[quadlet.Problems](err); ok {
		return connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	}
	return err
}

// badName returns err, which quadlet.CheckName returned, as InvalidArgument.
func badName(err error) error {
	return connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
}

// problemsOf returns err as the problems it lists; ok is false when err is
// nil or is not Problems.
func problemsOf(err error) (problems []*pb.WorkloadProblem, ok bool) {
	ps, ok := errors.AsType[quadlet.Problems](err)
	if !ok {
		return nil, false
	}
	return problemMessages(ps), true
}

// problemMessages returns ps as the API reports them.
func problemMessages(ps quadlet.Problems) []*pb.WorkloadProblem {
	var messages []*pb.WorkloadProblem
	for _, p := range ps {
		messages = append(messages, &pb.WorkloadProblem{Line: uint32(p.Line), Message: p.Message})
	}
	return messages
}

// settingsOf returns settings, the lines only in a file, as the API reports
// them.
func settingsOf(settings []quadlet.Setting) []*pb.WorkloadSetting {
	var out []*pb.WorkloadSetting
	for _, s := range settings {
		out = append(out, &pb.WorkloadSetting{Line: uint32(s.Line), Section: s.Section, Key: s.Key, Value: s.Value})
	}
	return out
}

// fileFromFields returns the file for f, the fields of a request, as
// quadlet.FileFromFields makes it; its error is Problems, or InvalidArgument
// for a number of copies whose failover is neither MOVE nor STAY. With
// all_nodes the failover is not used.
func fileFromFields(f *pb.WorkloadFields, current []byte) ([]byte, error) {
	fields := quadlet.Fields{
		Image:    f.GetImage(),
		Command:  f.GetCommand(),
		Copies:   f.GetCopies(),
		AllNodes: f.GetAllNodes(),
		Nodes:    f.GetNodes(),
		Devices:  f.GetDevices(),
		Local:    f.GetLocal(),
		Synced:   f.GetSynced(),
	}
	for _, r := range f.GetRemote() {
		fields.Remote = append(fields.Remote, quadlet.Remote{Share: r.GetShareId(), Path: r.GetPath(), ReadOnly: r.GetReadOnly()})
	}
	if !f.GetAllNodes() {
		switch f.GetFailover() {
		case pb.Failover_FAILOVER_MOVE:
			fields.Failover = quadlet.FailoverMove
		case pb.Failover_FAILOVER_STAY:
			fields.Failover = quadlet.FailoverStay
		default:
			return nil, connect.Errorf(connect.CodeInvalidArgument, "a number of copies needs a failover, MOVE or STAY; the request gives %v", f.GetFailover())
		}
	}
	var portProblems quadlet.Problems
	for _, p := range f.GetPorts() {
		if p.GetHost() > math.MaxUint16 || p.GetContainer() > math.MaxUint16 {
			// Not a uint16, which a Port holds: it would wrap into a valid port.
			portProblems = append(portProblems, quadlet.Problem{Message: fmt.Sprintf("port %d:%d is not valid: ports run from 1 to 65535", p.GetHost(), p.GetContainer())})
			continue
		}
		fields.Ports = append(fields.Ports, quadlet.Port{Host: uint16(p.GetHost()), Container: uint16(p.GetContainer()), Protocol: p.GetProtocol()})
	}
	for _, e := range f.GetEnvironment() {
		fields.Environment = append(fields.Environment, quadlet.EnvVar{Key: e.GetKey(), Value: e.GetValue()})
	}
	file, err := quadlet.FileFromFields(fields, current)
	if len(portProblems) == 0 {
		return file, err
	}
	// One answer lists every problem: quadlet's of the rest, and the ports'.
	problems, ok := errors.AsType[quadlet.Problems](err)
	if err != nil && !ok {
		return nil, err
	}
	return nil, append(problems, portProblems...)
}

// fieldsMessage returns f, fields quadlet read from a file, as the API
// reports them.
func fieldsMessage(f quadlet.Fields) *pb.WorkloadFields {
	out := &pb.WorkloadFields{Image: f.Image, Command: f.Command, Copies: f.Copies, AllNodes: f.AllNodes, Nodes: f.Nodes, Failover: pb.Failover_FAILOVER_MOVE, Devices: f.Devices, Local: f.Local, Synced: f.Synced}
	if f.Failover == quadlet.FailoverStay {
		out.Failover = pb.Failover_FAILOVER_STAY
	}
	for _, r := range f.Remote {
		out.Remote = append(out.Remote, &pb.RemoteFolder{ShareId: r.Share, Path: r.Path, ReadOnly: r.ReadOnly})
	}
	for _, p := range f.Ports {
		out.Ports = append(out.Ports, &pb.WorkloadPort{Host: uint32(p.Host), Container: uint32(p.Container), Protocol: p.Protocol})
	}
	for _, e := range f.Environment {
		out.Environment = append(out.Environment, &pb.WorkloadEnv{Key: e.Key, Value: e.Value})
	}
	return out
}
