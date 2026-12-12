package api

import (
	"context"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/shares"
	"github.com/szatmary/homestead/internal/store"
)

// sharesService is SharesService: the shares on other machines that
// containers' Remote folders use. A password goes in, sealed, and never
// comes out.
type sharesService struct {
	node Node
	// test connects to a share from this node, as shares.Test does, and
	// says why it can't in a few words.
	test func(context.Context, shares.Login) error
}

// Save checks the share a request gives, tests it from this node, and
// stores it, as public.proto states. An edit with no password tests and
// keeps the share's own, unless it changes the machine or the user: the
// password never goes to another. Whether the name is taken is checked
// before the test, so that a clash is told at once, and again under the
// node's write lock, with the write, which also refuses the edit of a share
// that changed while it was tested.
func (s sharesService) Save(ctx context.Context, req *pb.SharesServiceSaveRequest) (*pb.SharesServiceSaveResponse, error) {
	rec := &pb.ShareRecord{Name: req.GetName(), Machine: req.GetMachine(), Share: req.GetShare(), User: req.GetUser()}
	for _, err := range []error{shares.CheckName(rec.Name), shares.CheckMachine(rec.Machine), shares.CheckShare(rec.Share), shares.CheckUser(rec.User)} {
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
		}
	}
	id, password, editing := req.GetId(), req.GetPassword(), req.GetId() != ""
	var read store.Record // the share as it was before the test, for an edit
	if editing {
		var ok bool
		var err error
		if read, ok, err = s.node.Store().Get(records.ShareKey(id)); err != nil {
			return nil, err
		}
		if !ok {
			return nil, noShare(id)
		}
	} else {
		id = uuid.NewString()
	}
	if err := s.nameFree(id, rec.Name); err != nil {
		return nil, err
	}
	if password == "" && editing {
		old, err := records.CheckedShare(read)
		if err != nil {
			return nil, err
		}
		if old.GetMachine() != rec.Machine || old.GetUser() != rec.User {
			return nil, connect.NewError(connect.CodeInvalidArgument, "password needed")
		}
		if password, err = s.node.Keyring().OpenSharePassword(old); err != nil {
			return nil, err
		}
		rec.Password, rec.DataKeyId = old.GetPassword(), old.GetDataKeyId()
	} else if err := shares.CheckPassword(password); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	}
	if err := s.test(ctx, shares.Login{Machine: rec.Machine, Share: rec.Share, User: rec.User, Password: password}); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error()).WithCause(err)
	}
	if rec.Password == nil {
		dk, err := s.node.Keyring().Current(s.node.Store())
		if err != nil {
			return nil, err
		}
		if rec.Password, err = secrets.SealSharePassword(dk, id, password); err != nil {
			return nil, err
		}
		rec.DataKeyId = dk.ID
	}
	value, err := records.ShareValue(records.Share{ID: id, ShareRecord: rec})
	if err != nil {
		return nil, err
	}
	_, err = s.node.WriteIf(records.ShareKey(id), value, func(current store.Record, ok bool) error {
		switch {
		case editing && !ok:
			return noShare(id)
		case editing && current.Stamp != read.Stamp:
			return connect.Errorf(connect.CodeAborted, "the share changed while it was tested: save again")
		}
		return s.nameFree(id, rec.Name)
	})
	if err != nil {
		return nil, err
	}
	return &pb.SharesServiceSaveResponse{Id: id}, nil
}

// Remove removes the share a request names, as public.proto states: the
// checks and the delete are one step under the node's write lock.
func (s sharesService) Remove(_ context.Context, req *pb.SharesServiceRemoveRequest) (*pb.SharesServiceRemoveResponse, error) {
	id := req.GetId()
	err := s.node.DeleteIf(records.ShareKey(id), func(_ store.Record, ok bool) error {
		if !ok {
			return noShare(id)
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
	return &pb.SharesServiceRemoveResponse{}, nil
}

// nameFree returns AlreadyExists if a share other than id has name, in any
// case.
func (s sharesService) nameFree(id, name string) error {
	all, err := records.Shares(s.node.Store())
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(all, func(sh records.Share) bool { return sh.ID != id && strings.EqualFold(sh.GetName(), name) }); i >= 0 {
		return connect.Errorf(connect.CodeAlreadyExists, "a share is already named %s", all[i].GetName())
	}
	return nil
}

// noShare is the NotFound of a share ID that no share has.
func noShare(id string) error {
	return connect.Errorf(connect.CodeNotFound, "no share has the ID %s", id)
}

// usersOf returns the names of the containers among ws whose Remote
// folders use each share, by its ID, in the order of ws, each once.
func usersOf(ws []records.Workload) map[string][]string {
	users := map[string][]string{}
	for _, w := range ws {
		for _, r := range w.Remote {
			if !slices.Contains(users[r.Share], w.Name) {
				users[r.Share] = append(users[r.Share], w.Name)
			}
		}
	}
	return users
}

// shareProblems are the problems nodes report with shares, by share ID.
type shareProblems map[string][]*pb.ShareProblem

// add adds the problems node id reports, named as nodes, which holds every
// node record by ID, names it.
func (sp shareProblems) add(nodes map[string]*pb.NodeRecord, id uuid.UUID, reported []membership.ShareProblem) {
	for _, p := range reported {
		sp[p.Share] = append(sp[p.Share], &pb.ShareProblem{NodeId: id.String(), NodeName: nodes[id.String()].GetName(), Problem: p.Problem})
	}
}

// sharesView returns every share in st as the page shows it, with no
// password, ordered by name, in any case, with the containers among ws,
// sorted by name, that use it, and the problems of problems with it,
// ordered as the Nodes list is.
func sharesView(st *store.Store, ws []records.Workload, problems shareProblems) ([]*pb.Share, error) {
	all, err := records.Shares(st)
	if err != nil {
		return nil, err
	}
	users := usersOf(ws)
	out := make([]*pb.Share, len(all))
	for i, sh := range all {
		ps := problems[sh.ID]
		slices.SortFunc(ps, func(a, b *pb.ShareProblem) int {
			return nodeOrder(a.GetNodeName(), a.GetNodeId(), b.GetNodeName(), b.GetNodeId())
		})
		out[i] = &pb.Share{Id: sh.ID, Name: sh.GetName(), Machine: sh.GetMachine(), Share: sh.GetShare(), User: sh.GetUser(), UsedBy: users[sh.ID], Problems: ps}
	}
	slices.SortFunc(out, func(a, b *pb.Share) int {
		return strings.Compare(strings.ToLower(a.GetName()), strings.ToLower(b.GetName()))
	})
	return out, nil
}
