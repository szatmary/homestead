package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// The kept logs (services/logstore.go): the lines of the containers with
// Keep logs on, which the services in charge of the logs' Cluster folder
// keep (LogService). Each node sends its containers' lines to the leader
// (logkeeper.go), which checks that they are the node's to keep and passes
// them on (keepLog), and sweeps those of the containers that are gone
// (logsweep.go). A node that holds the store reads them for the API
// (readKeptLogs).

// logsAway is what a caller of the API is told of a read of the kept logs
// that can't reach them.
const logsAway = "the kept logs can't be reached now"

// errLogsUnavailable is wrapped by the error of a call of the kept logs that
// the services in charge of their folder didn't answer (notInCharge), or
// that has none to go to.
var errLogsUnavailable = errors.New("daemon: " + logsAway)

// logsTimeout bounds each call of the kept logs.
const logsTimeout = 10 * time.Second

// logOwner is the container name, created at created, as the kept logs name
// it.
func logOwner(name string, created time.Time) *pb.LogOwner {
	return &pb.LogOwner{Container: name, Created: timestamppb.New(created)}
}

// callKeptLogs makes call, which what names, to the LogService of the
// services in charge of the kept logs. Its error wraps errLogsUnavailable if
// they didn't answer it: they may have done as it asks all the same.
func callKeptLogs[R any](c *Core, what string, call func(pbconnect.LogServiceClient) (R, error)) (resp R, err error) {
	client, err := c.copyInCharge(records.LogsName, logsTimeout)
	if err != nil {
		return resp, fmt.Errorf("%w: %w", errLogsUnavailable, err)
	}
	resp, err = call(pbconnect.NewLogServiceClient(client))
	switch {
	case err == nil:
		return resp, nil
	case notInCharge(err):
		return resp, fmt.Errorf("%w: %s: %w", errLogsUnavailable, what, err)
	}
	// Not wrapping err, whose code isn't the caller's.
	return resp, fmt.Errorf("daemon: the kept logs didn't %s: %v", what, err)
}

// readKeptLogs is api.Config.KeptLogs.
func (c *Core) readKeptLogs(ctx context.Context, req *pb.LogReadRequest) (*pb.LogReadResponse, error) {
	resp, err := callKeptLogs(c, "read lines", func(logs pbconnect.LogServiceClient) (*pb.LogReadResponse, error) {
		return logs.Read(ctx, req)
	})
	if errors.Is(err, errLogsUnavailable) {
		return nil, connect.NewError(connect.CodeUnavailable, logsAway).WithCause(err)
	}
	return resp, err
}

// errNotKept is the error of lines that aren't the sending node's to keep.
var errNotKept = errors.New("daemon: the node runs no such container with its logs kept")

// keepLog keeps the lines of req, which node sent, as PeerService.KeepLog
// says. Only the leader does: any other node returns ErrNotLeader or
// ErrNoLeader.
func (c *Core) keepLog(ctx context.Context, node uuid.UUID, req *pb.KeepLogRequest) error {
	if err := c.checkLeading(); err != nil {
		return err
	}
	owner := req.GetOwner()
	err := c.WithStore(func(s *store.Store, _ *secrets.Keyring) error {
		w, ok, err := records.WorkloadNamed(s, owner.GetContainer())
		if err != nil {
			return err
		}
		if !ok || !w.Placement.KeepLogs || !w.Created.Equal(owner.GetCreated().AsTime()) {
			return errNotKept
		}
		as, err := records.Assignments(s)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(as, func(a records.Assignment) bool { return a.Name == w.Name && slices.Contains(a.Nodes, node) }) {
			return errNotKept
		}
		return nil
	})
	if err != nil {
		return err
	}
	_, err = callKeptLogs(c, "keep lines", func(logs pbconnect.LogServiceClient) (*pb.LogAppendResponse, error) {
		return logs.Append(ctx, &pb.LogAppendRequest{Owner: owner, NodeId: node.String(), Lines: req.GetLines(), Again: req.GetAgain()})
	})
	return err
}

// KeepLog keeps the lines of the calling node (keepLog). It must be served
// behind transport.RequireNode, which names the caller.
func (p peerLogs) KeepLog(ctx context.Context, req *pb.KeepLogRequest) (*pb.KeepLogResponse, error) {
	caller, ok := transport.NodeFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeInternal, "daemon: KeepLog names no calling node: it must be served behind transport.RequireNode")
	}
	err := p.core.keepLog(ctx, caller, req)
	code := connect.CodeInternal
	switch {
	case err == nil:
		return &pb.KeepLogResponse{}, nil
	case errors.Is(err, errNotKept):
		code = connect.CodePermissionDenied
	case errors.Is(err, ErrNotLeader), errors.Is(err, ErrNoLeader), errors.Is(err, errLogsUnavailable):
		code = connect.CodeUnavailable
	}
	return nil, connect.NewError(code, err.Error()).WithCause(err)
}
