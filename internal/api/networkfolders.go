package api

import (
	"context"
	"path"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/shares"
	"github.com/szatmary/homestead/internal/store"
)

// networkFoldersService is NetworkFoldersService: the network folders that
// containers' Network folders use, each a folder on a node.
type networkFoldersService struct {
	node Node
	// checkFolder has node check that path, a folder there, can be a
	// network folder's, read only or not, and says why not in a few words.
	checkFolder func(ctx context.Context, node uuid.UUID, path string) error
	// browseFolder has node list the folders in path, a folder there, and
	// says why it didn't in a few words.
	browseFolder func(ctx context.Context, node uuid.UUID, path string) (*pb.NetworkFoldersServiceBrowseResponse, error)
}

// Browse has a node list the folders in a folder there, for a network folder's
// folder picker, as public.proto states: the path is held to Save's rule,
// and the node must be an approved member. A folder whose path the rule
// refuses is left out: it could be neither gone into nor chosen.
func (s networkFoldersService) Browse(ctx context.Context, req *pb.NetworkFoldersServiceBrowseRequest) (*pb.NetworkFoldersServiceBrowseResponse, error) {
	if err := shares.CheckPath(req.GetPath()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	}
	node, err := s.approvedNode(req.GetNodeId())
	if err != nil {
		return nil, err
	}
	resp, err := s.browseFolder(ctx, node, req.GetPath())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error()).WithCause(err)
	}
	resp.Folders = slices.DeleteFunc(resp.Folders, func(f *pb.BrowsedFolder) bool {
		return shares.CheckPath(path.Join(req.GetPath(), f.GetName())) != nil
	})
	return resp, nil
}

// Save checks the network folder a request gives, has its node check its
// folder, and stores it, as public.proto states. Whether the name is taken, and
// whether the node is an approved member, are checked before the folder, so
// that either is told at once, and again under the node's write lock, with the
// write. An edit that keeps the network folder's node and folder doesn't check
// the folder again, so a network folder is renamed, or made writable or read
// only, while its node is offline.
func (s networkFoldersService) Save(ctx context.Context, req *pb.NetworkFoldersServiceSaveRequest) (*pb.NetworkFoldersServiceSaveResponse, error) {
	rec := &pb.ShareRecord{Name: req.GetName(), NodeId: req.GetNodeId(), Path: req.GetPath(), ReadOnly: req.GetReadOnly()}
	for _, err := range []error{shares.CheckName(rec.Name), shares.CheckPath(rec.Path)} {
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
		}
	}
	node, err := s.approvedNode(rec.NodeId)
	if err != nil {
		return nil, err
	}
	id, editing := req.GetId(), req.GetId() != ""
	check := true // the share is new, or its node or folder changes
	if editing {
		r, ok, err := s.node.Store().Get(records.ShareKey(id))
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, noNetworkFolder(id)
		}
		before, err := records.CheckedShare(r)
		if err != nil {
			return nil, err
		}
		check = before.GetNodeId() != rec.NodeId || before.GetPath() != rec.Path
	} else {
		id = uuid.NewString()
	}
	if err := s.nameFree(id, rec.Name); err != nil {
		return nil, err
	}
	if check {
		if err := s.checkFolder(ctx, node, rec.Path); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error()).WithCause(err)
		}
	}
	value, err := records.ShareValue(records.Share{ID: id, ShareRecord: rec})
	if err != nil {
		return nil, err
	}
	_, err = s.node.WriteIf(records.ShareKey(id), value, func(_ store.Record, ok bool) error {
		if editing && !ok {
			return noNetworkFolder(id)
		}
		if _, err := s.approvedNode(rec.NodeId); err != nil {
			return err
		}
		return s.nameFree(id, rec.Name)
	})
	if err != nil {
		return nil, err
	}
	return &pb.NetworkFoldersServiceSaveResponse{Id: id}, nil
}

// approvedNode returns the node whose ID is id if it is an approved
// member: InvalidArgument if id is no canonical UUID, and otherwise
// FailedPrecondition, in a few words that name the node, as its record
// does, and never give its ID: "no such node", "hub1 isn't approved", or
// "that node left", as a removed node's record keeps no name.
func (s networkFoldersService) approvedNode(id string) (uuid.UUID, error) {
	node, err := uuid.Parse(id)
	if err != nil || node.String() != id {
		return uuid.Nil, connect.Errorf(connect.CodeInvalidArgument, "no node has the ID %q", id)
	}
	rec, ok, err := records.Node(s.node.Store(), node)
	switch {
	case err != nil:
		return uuid.Nil, err
	case !ok:
		return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition, "no such node")
	case rec.GetState() == pb.NodeState_NODE_STATE_REMOVED:
		return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition, "that node left")
	case rec.GetState() != pb.NodeState_NODE_STATE_APPROVED:
		return uuid.Nil, connect.NewError(connect.CodeFailedPrecondition, rec.GetName()+" isn't approved")
	}
	return node, nil
}

// Remove removes the network folder a request names, as public.proto states: the
// checks and the delete are one step under the node's write lock.
func (s networkFoldersService) Remove(_ context.Context, req *pb.NetworkFoldersServiceRemoveRequest) (*pb.NetworkFoldersServiceRemoveResponse, error) {
	id := req.GetId()
	err := s.node.DeleteIf(records.ShareKey(id), func(_ store.Record, ok bool) error {
		if !ok {
			return noNetworkFolder(id)
		}
		ws, err := records.Workloads(s.node.Store())
		if err != nil {
			return err
		}
		if users := usersOf(ws)[id]; len(users) > 0 {
			return connect.Errorf(connect.CodeFailedPrecondition, "used by %s", strings.Join(users, ", "))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &pb.NetworkFoldersServiceRemoveResponse{}, nil
}

// nameFree returns AlreadyExists if a network folder other than id has name, in
// any case.
func (s networkFoldersService) nameFree(id, name string) error {
	all, err := records.Shares(s.node.Store())
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(all, func(sh records.Share) bool { return sh.ID != id && strings.EqualFold(sh.GetName(), name) }); i >= 0 {
		return connect.Errorf(connect.CodeAlreadyExists, "a network folder is already named %s", all[i].GetName())
	}
	return nil
}

// noNetworkFolder is the NotFound of a network folder ID that no network folder
// has.
func noNetworkFolder(id string) error {
	return connect.Errorf(connect.CodeNotFound, "no network folder has the ID %s", id)
}

// usersOf returns the names of the containers among ws whose Network
// folders use each network folder, by its ID, in the order of ws, each once.
func usersOf(ws []records.Workload) map[string][]string {
	users := map[string][]string{}
	for _, w := range ws {
		for _, r := range w.Network {
			if !slices.Contains(users[r.Share], w.Name) {
				users[r.Share] = append(users[r.Share], w.Name)
			}
		}
	}
	return users
}

// networkFolderProblems are the problems nodes report with network folders, by
// network folder ID.
type networkFolderProblems map[string][]*pb.NetworkFolderProblem

// add adds the problems node id reports, named as nodes, which holds every
// node record by ID, names it.
func (sp networkFolderProblems) add(nodes map[string]*pb.NodeRecord, id uuid.UUID, reported []membership.ShareProblem) {
	for _, p := range reported {
		sp[p.Share] = append(sp[p.Share], &pb.NetworkFolderProblem{NodeId: id.String(), NodeName: nodes[id.String()].GetName(), Problem: p.Problem})
	}
}

// networkFoldersView returns every network folder in st as the page shows it,
// ordered by name, in any case, with the name of its node, as nodes, which
// holds every node record by ID, has it, whether that node was removed, the
// containers among ws, sorted by name, that use it, and the problems of
// problems with it, ordered as the Nodes list is.
func networkFoldersView(st *store.Store, ws []records.Workload, nodes map[string]*pb.NodeRecord, problems networkFolderProblems) ([]*pb.NetworkFolder, error) {
	all, err := records.Shares(st)
	if err != nil {
		return nil, err
	}
	users := usersOf(ws)
	out := make([]*pb.NetworkFolder, len(all))
	for i, sh := range all {
		ps := problems[sh.ID]
		slices.SortFunc(ps, func(a, b *pb.NetworkFolderProblem) int {
			return nodeOrder(a.GetNodeName(), a.GetNodeId(), b.GetNodeName(), b.GetNodeId())
		})
		out[i] = &pb.NetworkFolder{
			Id: sh.ID, Name: sh.GetName(), NodeId: sh.GetNodeId(), NodeName: nodes[sh.GetNodeId()].GetName(),
			NodeRemoved: nodes[sh.GetNodeId()].GetState() == pb.NodeState_NODE_STATE_REMOVED, Path: sh.GetPath(),
			ReadOnly: sh.GetReadOnly(), UsedBy: users[sh.ID], Problems: ps,
		}
	}
	slices.SortFunc(out, func(a, b *pb.NetworkFolder) int {
		return strings.Compare(strings.ToLower(a.GetName()), strings.ToLower(b.GetName()))
	})
	return out, nil
}
