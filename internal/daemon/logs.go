package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/api"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
)

const (
	// logPoll is how long followLog waits between two looks at the logs.
	logPoll = 500 * time.Millisecond
	// logKeepalive is how often it sends an empty message.
	logKeepalive = 15 * time.Second
	// maxLogLines is the most lines of one message.
	maxLogLines = 500
)

// logs is api.Config.Logs: it reads the logs here if node is this node, and
// otherwise asks node for them (PeerService.Log).
func (c *Core) logs(ctx context.Context, node uuid.UUID, name string, tail uint32, follow bool, send func([]*pb.LogLine) error) error {
	if node == c.id.ID {
		return c.followLog(ctx, name, tail, follow, send)
	}
	addr, ok := c.addressOf(node)
	if !ok {
		return fmt.Errorf("%w: no address is known for node %s", api.ErrNodeOffline, node)
	}
	ctx, cancel := context.WithCancel(transport.WithPeer(ctx, node))
	defer cancel()
	stream, err := c.peerClient(addr).Log(ctx, &pb.PeerLogRequest{Name: name, Tail: tail, Follow: follow})
	if err != nil {
		return logsError(node, err)
	}
	defer stream.Close()
	for {
		msg, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return logsError(node, err)
		}
		if err := send(msg.GetLines()); err != nil {
			return err
		}
	}
}

// logsError is the error of a call of node's Log that failed with err:
// api.ErrNodeOffline, unless node itself answered with an error that isn't
// that it is stopping.
func logsError(node uuid.UUID, err error) error {
	if e, ok := errors.AsType[*connect.Error](err); ok && e.IsRemote() && e.Code() != connect.CodeUnavailable {
		if e.Code() == connect.CodeNotFound {
			return err
		}
		return fmt.Errorf("daemon: the logs on node %s: %w", node, errors.New(err.Error())) // its code isn't the caller's
	}
	return fmt.Errorf("%w: node %s: %w", api.ErrNodeOffline, node, err)
}

// followLog sends the logs of the container name on this node: its last tail
// lines, and, with follow, then an empty message, the new lines, looking for
// them every logPoll, and an empty message every logKeepalive, until ctx
// ends. It looks again only once all it found is sent. It is NotFound if
// the node's list has no such container, or no longer.
func (c *Core) followLog(ctx context.Context, name string, tail uint32, follow bool, send func([]*pb.LogLine) error) (err error) {
	f, err := c.reconciler.Follow(name, int(tail))
	if err != nil {
		return logEnd(ctx, err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if err := sendNew(ctx, f, send); err != nil || !follow {
		return logEnd(ctx, err)
	}
	if err := send(nil); err != nil {
		return logEnd(ctx, err)
	}
	alive := c.cfg.Clock.NewTicker(logKeepalive)
	defer alive.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-alive.C():
			err = send(nil)
		case <-c.cfg.Clock.After(logPoll):
			err = sendNew(ctx, f, send)
		}
		if err != nil {
			return logEnd(ctx, err)
		}
	}
}

// logEnd is what followLog returns as err ends it: nothing once ctx has
// ended.
func logEnd(ctx context.Context, err error) error {
	switch {
	case ctx.Err() != nil:
		return nil
	case errors.Is(err, workload.ErrNotHere):
		return connect.NewError(connect.CodeNotFound, err.Error()).WithCause(err)
	}
	return err
}

// sendNew looks once for what is new in f, and sends it.
func sendNew(ctx context.Context, f *workload.Follower, send func([]*pb.LogLine) error) error {
	entries, err := f.Poll(ctx)
	if err != nil {
		return err
	}
	for part := range slices.Chunk(entries, maxLogLines) {
		lines := make([]*pb.LogLine, len(part))
		for i, e := range part {
			lines[i] = logLine(e)
		}
		if err := send(lines); err != nil {
			return err
		}
	}
	return nil
}

func logLine(e workload.LogEntry) *pb.LogLine {
	switch e.Mark {
	case workload.MarkNone:
	case workload.MarkRestarted:
		return &pb.LogLine{Mark: pb.LogMark_LOG_MARK_RESTARTED}
	case workload.MarkSkipped:
		return &pb.LogLine{Mark: pb.LogMark_LOG_MARK_SKIPPED}
	case workload.MarkSecretsUnknown:
		return &pb.LogLine{Mark: pb.LogMark_LOG_MARK_SECRETS_UNKNOWN}
	default:
		panic(fmt.Sprintf("daemon: a log entry has the mark %d, which no LogMark is for", e.Mark))
	}
	if e.Podman {
		return &pb.LogLine{Source: pb.LogSource_LOG_SOURCE_PODMAN, Text: e.Text}
	}
	return &pb.LogLine{Source: pb.LogSource_LOG_SOURCE_APP, Time: timestamppb.New(e.Time), Text: e.Text}
}

// peerLogs is PeerService's Log and KeepLog, as every node serves them.
type peerLogs struct{ core *Core }

// Log sends the logs of a container here (followLog) to a node that holds
// the store, checked again before each message. It must be served behind
// transport.RequireNode, which names the caller.
func (p peerLogs) Log(ctx context.Context, req *pb.PeerLogRequest, stream pbconnect.PeerServiceLogServerStream) error {
	caller, ok := transport.NodeFromContext(ctx)
	if !ok {
		return connect.NewError(connect.CodeInternal, "daemon: Log names no calling node: it must be served behind transport.RequireNode")
	}
	allowed := func() error {
		if !p.core.view.ranked(caller) {
			return connect.Errorf(connect.CodePermissionDenied, "daemon: Log: node %s holds no store", caller)
		}
		return nil
	}
	if err := allowed(); err != nil {
		return err
	}
	return p.core.followLog(ctx, req.GetName(), req.GetTail(), req.GetFollow(), func(lines []*pb.LogLine) error {
		if err := allowed(); err != nil {
			return err
		}
		return stream.Send(&pb.PeerLogResponse{Lines: lines})
	})
}
