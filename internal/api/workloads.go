package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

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
	"github.com/szatmary/homestead/internal/secretname"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/workload"
)

// workloadsService is WorkloadsService: the containers the cluster runs
// (spec §6.6). It reads the store, and an image's registry for the folders
// it names; a worker, which holds no store, forwards every call
// (Forwarder).
type workloadsService struct {
	node Node
	auth *auth.Service // authenticates a Watch's caller again as it wakes, and a Logs' as it sends
	// dataDirs are the directories where Homestead keeps its own files, which
	// a container may not mount (quadlet.Allow).
	dataDirs []string
	// imageFolders reads the folders an image names (Config.ImageFolders).
	imageFolders func(ctx context.Context, image string) ([]string, error)
	// logs reads the logs of a container on a node (Config.Logs).
	logs func(ctx context.Context, node uuid.UUID, name string, tail uint32, follow bool, send func([]*pb.LogLine) error) error
	// readKept reads a page of a container's kept logs (Config.KeptLogs).
	readKept func(ctx context.Context, req *pb.LogReadRequest) (*pb.LogReadResponse, error)
	log      *slog.Logger   // Config.Log
	secrets  *recipeSecrets // has a save and a Remove delete no secret in use
	updates  *imageUpdates  // the changes of the containers' images
}

// Create stores the container's definition, with the new values of its
// secrets, only if no container has the name. It checks before it has the
// node put any value in the KV, and checks again with the write, as one step
// under the node's write lock (save).
func (s workloadsService) Create(ctx context.Context, req *pb.WorkloadsServiceCreateRequest) (*pb.WorkloadsServiceCreateResponse, error) {
	name := req.GetName()
	if err := quadlet.CheckWorkloadName(name); err != nil {
		return nil, badName(err)
	}
	if err := nameFree(s.node.Store(), name); err != nil {
		return nil, err
	}
	file, err := fileOf(req.GetSource(), nil)
	if err != nil {
		return nil, err
	}
	def, err := s.definitionOf(name, file)
	if err != nil {
		return nil, err
	}
	value, err := records.WorkloadValue(name, file, s.node.Clock().Now())
	if err != nil {
		return nil, err
	}
	values, err := s.storeValuesFor(ctx, def, req.GetSecretValues())
	if err != nil {
		return nil, err
	}
	stamp, err := s.save(ctx, name, def, values, func(st *store.Store) ([]byte, []quadlet.SecretUse, error) {
		return value, nil, nameFree(st, name)
	})
	if err != nil {
		return nil, err
	}
	return &pb.WorkloadsServiceCreateResponse{Version: records.Version(stamp), Ignored: problemMessages(quadlet.Ignored(file))}, nil
}

// nameFree returns AlreadyExists if st holds a container called name.
func nameFree(st *store.Store, name string) error {
	_, ok, err := st.Get(records.WorkloadKey(name))
	switch {
	case err != nil:
		return err
	case ok:
		return connect.Errorf(connect.CodeAlreadyExists, "a container called %s exists", name)
	}
	return nil
}

// Update replaces the container's definition, and stores the new values of
// its secrets, only if the container is still at the version the caller
// read: the check and the write are one step under the node's write lock
// (save). A definition given as fields edits the stored file, which the
// version names, so that what the fields do not name stays. A stopped
// container stays stopped. An Update without a version is refused: it names no
// read to check.
func (s workloadsService) Update(ctx context.Context, req *pb.WorkloadsServiceUpdateRequest) (*pb.WorkloadsServiceUpdateResponse, error) {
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
	if w.Version() != req.GetVersion() {
		return nil, errChanged
	}
	file, err := fileOf(req.GetSource(), w.Rec.GetFile())
	if err != nil {
		return nil, err
	}
	def, err := s.definitionOf(name, file)
	if err != nil {
		return nil, err
	}
	values, err := s.storeValuesFor(ctx, def, req.GetSecretValues())
	if err != nil {
		return nil, err
	}
	stamp, err := s.save(ctx, name, def, values, func(st *store.Store) ([]byte, []quadlet.SecretUse, error) {
		current, ok, err := records.WorkloadNamed(st, name)
		switch {
		case err != nil:
			return nil, nil, err
		case !ok:
			return nil, nil, noContainer(name)
		case current.Version() != req.GetVersion():
			return nil, nil, errChanged
		}
		value, err := current.WithFile(file)
		return value, current.Secrets, err
	})
	if err != nil {
		return nil, err
	}
	return &pb.WorkloadsServiceUpdateResponse{Version: records.Version(stamp), Ignored: problemMessages(quadlet.Ignored(file))}, nil
}

// definitionOf returns what file, the definition of the container name, says,
// whose shares and secrets the write checks (save). A definition that breaks a
// rule, or whose Nodes= names a node that is no APPROVED member, or whose
// Device= names no share, or that uses a key or value quadlet.Allow refuses,
// is InvalidArgument. The node and device checks are made here, as the
// container is saved, and not by records.Check: a node a container names may
// be removed later, and a device unshared, and the record must still be
// accepted from the other nodes then.
func (s workloadsService) definitionOf(name string, file []byte) (quadlet.Definition, error) {
	def, err := quadlet.Check(name, file)
	if err != nil {
		return quadlet.Definition{}, badDefinition(err)
	}
	if err := quadlet.Allow(file, s.dataDirs...); err != nil {
		return quadlet.Definition{}, badDefinition(err)
	}
	// The node list is read before the write, so a node removed in that
	// window passes; that is fine, as a later removal never makes a stored
	// record invalid.
	nodes, err := records.Nodes(s.node.Store())
	if err != nil {
		return quadlet.Definition{}, err
	}
	for _, id := range def.Placement.Nodes {
		if !slices.ContainsFunc(nodes, func(n *pb.NodeRecord) bool {
			return n.GetState() == pb.NodeState_NODE_STATE_APPROVED && n.GetId() == id.String()
		}) {
			return quadlet.Definition{}, connect.Errorf(connect.CodeInvalidArgument, "no approved node has the ID %s", id)
		}
	}
	for _, share := range def.Devices {
		_, ok, err := s.node.Store().Get(store.Key{Kind: store.KindDevice, ID: share})
		if err != nil {
			return quadlet.Definition{}, err
		}
		if !ok {
			return quadlet.Definition{}, connect.Errorf(connect.CodeInvalidArgument, "no device named %s", share)
		}
	}
	return def, nil
}

// storeValuesFor checks values, the new values of secrets that a request gives
// by name, against def, the definition it saves, and then has the node put
// each in the KV, and returns the records that name them, ordered by name
// (storeValues), for the save to write. A name that breaks the rule of
// secret names, one of the cluster's own, one def does not name, or a value
// that is empty or over records.MaxSecretBytes, is InvalidArgument, naming
// the secret, before any value is put: no error shows a value.
func (s workloadsService) storeValuesFor(ctx context.Context, def quadlet.Definition, values map[string][]byte) ([]store.Record, error) {
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if err := checkNewValue(def, name, values[name]); err != nil {
			return nil, err
		}
	}
	return storeValues(ctx, s.node, values)
}

// checkNewValue returns InvalidArgument, naming the secret, unless value may
// be the new value of the secret name for a container whose definition is
// def, as storeValuesFor says.
func checkNewValue(def quadlet.Definition, name string, value []byte) error {
	switch err := records.CheckSecretName(name); {
	case err != nil:
		return connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	case strings.HasPrefix(name, secretname.SystemPrefix):
		return connect.Errorf(connect.CodeInvalidArgument, "%s is one of the cluster's own secrets", name)
	case !namesSecret(def.Secrets, name):
		return connect.Errorf(connect.CodeInvalidArgument, "the container names no secret called %s", name)
	}
	return checkSecretValue(name, value)
}

// checkSecretValue returns InvalidArgument, naming the secret and not
// showing the value, unless value is 1 to records.MaxSecretBytes bytes, as
// every new value of a secret must be.
func checkSecretValue(name string, value []byte) error {
	switch {
	case len(value) == 0:
		return connect.Errorf(connect.CodeInvalidArgument, "the value of %s is empty", name)
	case len(value) > records.MaxSecretBytes:
		return connect.Errorf(connect.CodeInvalidArgument, "the value of %s is %d bytes, more than the %d a secret may hold", name, len(value), records.MaxSecretBytes)
	}
	return nil
}

// namesSecret reports whether uses names the secret name.
func namesSecret(uses []quadlet.SecretUse, name string) bool {
	return slices.ContainsFunc(uses, func(u quadlet.SecretUse) bool { return u.Name == name })
}

// save writes the record of the container name, whose definition is def, with
// values, the records of the new values of its secrets, in one write under the
// node's write lock, so that no other write comes between its checks and the
// write: it writes only if next, which checks the record at the container's
// key, returns no error, and def names no network folder and no secret that is
// missing (networkFoldersExist, secretsExist). next returns the record's new
// value, and the secrets that the definition def replaces names, none for a new
// container: each that def does not name, and nothing else uses, is deleted
// in the same write (unusedSecrets). It returns the stamp of the container's
// record: its version. It may call next twice (recipeSecrets.deleting).
func (s workloadsService) save(ctx context.Context, name string, def quadlet.Definition, values []store.Record, next func(st *store.Store) (value []byte, was []quadlet.SecretUse, err error)) (hlc.Stamp, error) {
	var stamps []hlc.Stamp
	err := s.secrets.deleting(ctx, func(uses recipeUses) (err error) {
		stamps, err = s.node.WriteRecords(func(st *store.Store) ([]store.Record, error) {
			value, was, err := next(st)
			if err != nil {
				return nil, err
			}
			if err := networkFoldersExist(st, def.Network); err != nil {
				return nil, err
			}
			if err := secretsExist(st, def.Secrets, values); err != nil {
				return nil, err
			}
			unused, err := unusedSecrets(st, name, was, def.Secrets, uses)
			if err != nil {
				return nil, err
			}
			// The values come before the container, and the deletions after
			// it: a node that takes the records in turn never has the
			// container name a secret it lacks.
			return slices.Concat(values, []store.Record{{Key: records.WorkloadKey(name), Value: value}}, unused), nil
		})
		return err
	})
	if err != nil {
		return hlc.Stamp{}, err
	}
	return stamps[len(values)], nil
}

// networkFoldersExist returns InvalidArgument if a folder of network names no
// network folder in st. It is checked with the write, under the node's write
// lock, as a folder's Remove checks that no container uses it: no container is
// saved naming a network folder removed meanwhile.
func networkFoldersExist(st *store.Store, network []quadlet.NetworkFolder) error {
	for _, r := range network {
		_, ok, err := st.Get(records.ShareKey(r.Share))
		if err != nil {
			return err
		}
		if !ok {
			return connect.Errorf(connect.CodeInvalidArgument, "NetworkFolder=%s: no network folder has the ID %s", r, r.Share)
		}
	}
	return nil
}

// secretsExist returns InvalidArgument if a secret of uses is neither in st
// nor among values, the records of the new values written with it. It is
// checked with the write, under the node's write lock, as SecretsService's
// Delete checks that nothing uses the secret it deletes.
func secretsExist(st *store.Store, uses []quadlet.SecretUse, values []store.Record) error {
	for _, u := range uses {
		k := records.SecretKey(u.Name)
		if slices.ContainsFunc(values, func(r store.Record) bool { return r.Key == k }) {
			continue
		}
		_, ok, err := st.Get(k)
		if err != nil {
			return err
		}
		if !ok {
			return connect.Errorf(connect.CodeInvalidArgument, "no secret is called %s", u.Name)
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
// folders and its secrets stay; with delete_data, its folders are marked for
// deletion on every node (an erase record of the container's creation), and
// the secrets that nothing else uses are deleted with its record
// (removeWithData).
func (s workloadsService) Remove(ctx context.Context, req *pb.WorkloadsServiceRemoveRequest) (*pb.WorkloadsServiceRemoveResponse, error) {
	name := req.GetName()
	if !req.GetDeleteData() {
		if err := s.node.DeleteIf(records.WorkloadKey(name), func(_ store.Record, ok bool) error {
			if !ok {
				return noContainer(name)
			}
			return nil
		}); err != nil {
			return nil, err
		}
		return &pb.WorkloadsServiceRemoveResponse{}, nil
	}
	if err := s.secrets.deleting(ctx, func(uses recipeUses) error { return s.removeWithData(name, uses) }); err != nil {
		return nil, err
	}
	return &pb.WorkloadsServiceRemoveResponse{}, nil
}

// removeWithData marks the folders of the container name for deletion, and
// then deletes its record, with the secrets that nothing else uses, uses
// being the recipes' (unusedSecrets). The mark is written first: no node
// then sees a container made again under the name without it, and takes the
// folders it deletes. If the container then can't be deleted, the mark is
// taken back. Whether the recipes must be read is found before the mark, and
// again with the deletion: only if another container lets go of a secret in
// between is a mark written and taken back for it.
func (s workloadsService) removeWithData(name string, uses recipeUses) error {
	w, ok, err := records.WorkloadNamed(s.node.Store(), name)
	if err != nil {
		return err
	}
	if !ok {
		return noContainer(name)
	}
	if _, err := unusedSecrets(s.node.Store(), name, w.Secrets, nil, uses); err != nil {
		return err
	}
	mark := records.EraseKey(name, w.Created)
	value, err := records.EraseValue(w.Created)
	if err == nil {
		err = s.node.Write(mark, value)
	}
	if err != nil {
		return fmt.Errorf("container %s is not removed: its folders can't be marked for deletion: %w", name, err)
	}
	_, err = s.node.WriteRecords(func(st *store.Store) ([]store.Record, error) {
		now, ok, err := records.WorkloadNamed(st, name)
		switch {
		case err != nil:
			return nil, err
		case !ok:
			return nil, noContainer(name)
		case !now.Created.Equal(w.Created):
			return nil, errChanged
		}
		unused, err := unusedSecrets(st, name, now.Secrets, nil, uses)
		if err != nil {
			return nil, err
		}
		return append([]store.Record{{Key: records.WorkloadKey(name), Deleted: true}}, unused...), nil
	})
	if err != nil {
		if undo := s.node.Delete(mark); undo != nil {
			return errors.Join(err, fmt.Errorf("container %s's folders stay marked for deletion: %w", name, undo))
		}
		return err
	}
	return nil
}

// Stop has no node run the container, until Start.
func (s workloadsService) Stop(_ context.Context, req *pb.WorkloadsServiceStopRequest) (*pb.WorkloadsServiceStopResponse, error) {
	return &pb.WorkloadsServiceStopResponse{}, s.setStopped(req.GetName(), true)
}

// Start undoes Stop.
func (s workloadsService) Start(_ context.Context, req *pb.WorkloadsServiceStartRequest) (*pb.WorkloadsServiceStartResponse, error) {
	return &pb.WorkloadsServiceStartResponse{}, s.setStopped(req.GetName(), false)
}

// setStopped writes whether the container name is stopped, unless its record
// says so already.
func (s workloadsService) setStopped(name string, stopped bool) error {
	return changeRun(s.node, name, func(_ records.Workload, rec *pb.WorkloadRecord) error {
		rec.Stopped = stopped
		return nil
	})
}

// Restart has each node of the container restart its copy, once.
func (s workloadsService) Restart(_ context.Context, req *pb.WorkloadsServiceRestartRequest) (*pb.WorkloadsServiceRestartResponse, error) {
	return &pb.WorkloadsServiceRestartResponse{}, changeRun(s.node, req.GetName(), func(_ records.Workload, rec *pb.WorkloadRecord) error {
		if rec.GetStopped() {
			return connect.Errorf(connect.CodeFailedPrecondition, "%s is stopped", req.GetName())
		}
		rec.Restarted = records.EncodeStamp(s.node.Stamp())
		return nil
	})
}

// changeRun makes change to the record of the container name, whose
// definition it leaves, in one step under node's write lock: change is given
// the container as it is, and its record to edit. One that changes nothing
// writes nothing.
func changeRun(node Node, name string, change func(w records.Workload, rec *pb.WorkloadRecord) error) error {
	_, err := node.WriteRecords(func(st *store.Store) ([]store.Record, error) {
		w, ok, err := records.WorkloadNamed(st, name)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, noContainer(name)
		}
		value, err := w.WithRun(func(rec *pb.WorkloadRecord) error { return change(w, rec) })
		if err != nil || value == nil {
			return nil, err
		}
		return []store.Record{{Key: records.WorkloadKey(name), Value: value}}, nil
	})
	return err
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
// NodesService.Watch does, and ends as it does. It ends too once another node
// leads, which alone knows what becomes of the containers' images: the caller
// calls again, and Forwarder sends the call there.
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
		if _, _, another := s.node.LeaderClient(); another {
			return nil
		}
	}
}

// workloadWakes holds the kinds of record whose change wakes WorkloadsService
// Watch: the containers, where they are assigned, which node owns their Cluster
// folders, the nodes it lists them on, the network folders, and the tokens and
// sessions that its caller's credential names.
var workloadWakes = map[store.Kind]bool{
	store.KindWorkload:       true,
	store.KindAssignment:     true,
	store.KindClusterFolders: true,
	store.KindNode:           true,
	store.KindShare:          true,
	store.KindToken:          true,
	store.KindSession:        true,
}

// view returns every container, as this node sees them now: the definitions
// and the leader's assignments from its store, what it knows of their images
// if it leads (imageUpdates.states), and the state of each copy on
// its assigned nodes from this node's own report and the latest heartbeats of
// the others, and of each node's copy of its Cluster folders (copiesOf); and
// every network folder, with the problems the same reports give.
func (s workloadsService) view() (*pb.WorkloadsView, error) {
	images := s.updates.states()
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
	problems := networkFolderProblems{}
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
	copies, err := newCopySight(s.node, nodeList)
	if err != nil {
		return nil, err
	}
	view := &pb.WorkloadsView{}
	for _, w := range ws {
		out, err := workloadOf(w)
		if err != nil {
			return nil, err
		}
		images.show(out, w)
		// A container the leader has not placed yet has no assignment.
		if i := slices.IndexFunc(assignments, func(a records.Assignment) bool { return a.Name == w.Name }); i >= 0 {
			if err := showAssignment(out, assignments[i], nodes, reports); err != nil {
				return nil, err
			}
		}
		out.ClusterCopies = copies.copiesOf(w.Name, out.GetFields().GetCluster(), nodeList)
		view.Workloads = append(view.Workloads, out)
	}
	if view.NetworkFolders, err = networkFoldersView(st, ws, nodes, problems); err != nil {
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
		if stay && !out.GetStopped() && on.State == pb.WorkloadState_WORKLOAD_STATE_OFFLINE {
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
	out := &pb.Workload{
		Name:      w.Name,
		Version:   w.Version(),
		File:      string(w.Rec.GetFile()),
		Fields:    fieldsMessage(f),
		FileOnly:  settingsOf(settings),
		Ignored:   problemMessages(quadlet.Ignored(w.Rec.GetFile())),
		Stopped:   w.Rec.GetStopped(),
		CanGoBack: w.PreviousImage() != "",
	}
	if _, pinned := pinnedTo(w); pinned {
		out.RunningImage = w.RunImage()
	}
	return out, nil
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
	out.Links = linksOf(rec.GetHostname(), st.Web)
	out.Restarts = uint32(st.Restarts)
	if !st.RunningSince.IsZero() {
		out.RunningSince = timestamppb.New(st.RunningSince)
	}
	if !st.NextStart.IsZero() {
		out.NextStart = timestamppb.New(st.NextStart)
	}
	return out, nil
}

// linksOf returns the links to pages, which the node named hostname serves.
func linksOf(hostname string, pages []workload.WebPage) []*pb.WorkloadLink {
	var links []*pb.WorkloadLink
	for _, p := range pages {
		scheme := "http"
		if p.HTTPS {
			scheme = "https"
		}
		port := strconv.Itoa(int(p.Port))
		link := &pb.WorkloadLink{Url: scheme + "://" + localAddress(hostname, port) + p.Path, Label: ":" + port}
		if p.Path != "/" {
			link.Label += p.Path
		}
		links = append(links, link)
	}
	return links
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

// badDefinition returns err, an error of quadlet for a definition, as
// InvalidArgument if it is the user's: Problems, which it lists, or a name
// quadlet.CheckWorkloadName refuses (the caller checks names first, and passes
// that error here). Any other error is a bug, and is returned as it is:
// Internal.
func badDefinition(err error) error {
	if _, ok := errors.AsType[quadlet.Problems](err); ok {
		return connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	}
	return err
}

// badName returns err, a name check's refusal, as InvalidArgument.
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
		Cluster:  f.GetCluster(),
		KeepLogs: f.GetKeepLogs(),
		Group:    f.GetGroup(),
	}
	for _, r := range f.GetNetwork() {
		fields.Network = append(fields.Network, quadlet.NetworkFolder{Share: r.GetNetworkFolderId(), Path: r.GetPath(), ReadOnly: r.GetReadOnly()})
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
		fields.Environment = append(fields.Environment, quadlet.EnvVar{Key: e.GetKey(), Value: e.GetValue(), Secret: e.GetSecret()})
	}
	for _, sf := range f.GetSecretFiles() {
		fields.SecretFiles = append(fields.SecretFiles, quadlet.SecretFile{Path: sf.GetPath(), Secret: sf.GetSecret(), Mode: sf.GetMode()})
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
	out := &pb.WorkloadFields{Image: f.Image, Command: f.Command, Copies: f.Copies, AllNodes: f.AllNodes, Nodes: f.Nodes, Failover: pb.Failover_FAILOVER_MOVE, Devices: f.Devices, Local: f.Local, Cluster: f.Cluster, KeepLogs: f.KeepLogs, Group: f.Group}
	if f.Failover == quadlet.FailoverStay {
		out.Failover = pb.Failover_FAILOVER_STAY
	}
	for _, r := range f.Network {
		out.Network = append(out.Network, &pb.NetworkFolderUse{NetworkFolderId: r.Share, Path: r.Path, ReadOnly: r.ReadOnly})
	}
	for _, p := range f.Ports {
		out.Ports = append(out.Ports, &pb.WorkloadPort{Host: uint32(p.Host), Container: uint32(p.Container), Protocol: p.Protocol})
	}
	for _, e := range f.Environment {
		out.Environment = append(out.Environment, &pb.WorkloadEnv{Key: e.Key, Value: e.Value, Secret: e.Secret})
	}
	for _, sf := range f.SecretFiles {
		out.SecretFiles = append(out.SecretFiles, &pb.WorkloadSecretFile{Path: sf.Path, Secret: sf.Secret, Mode: sf.Mode})
	}
	return out
}
