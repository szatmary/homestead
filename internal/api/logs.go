package api

import (
	"cmp"
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
)

const (
	defaultLogTail = 500
	maxLogTail     = 5000
	// maxLogLines is the most lines of one message.
	maxLogLines = 500
	// logsKeepalive is how often a stream that follows sends an empty
	// message.
	logsKeepalive = 15 * time.Second
	// firstLinesLimit is how long the first lines of a stream that follows
	// wait for the nodes that haven't answered; and how long any call's then
	// wait for the kept ones.
	firstLinesLimit = 2 * time.Second
)

// ErrNodeOffline is Config.Logs' error for a node that can't be reached.
var ErrNodeOffline = errors.New("api: the node is offline")

// Logs streams the logs of a container, as public.proto states. A goroutine
// for each node reads its logs (logReader), and hands each message on only
// once the last was sent: while the caller takes nothing, so does this node.
//
// It checks the caller's credential again before each message, and ends as
// Watch does: with no error once the call's context ends. It returns once
// its goroutines have, which may use the node's store.
func (s workloadsService) Logs(ctx context.Context, req *pb.WorkloadsServiceLogsRequest, stream pbconnect.WorkloadsServiceLogsServerStream) error {
	tail := int(cmp.Or(req.GetTail(), defaultLogTail))
	if tail > maxLogTail {
		return connect.Errorf(connect.CodeInvalidArgument, "tail is %d, and can be at most %d", tail, maxLogTail)
	}
	if req.Before != nil {
		return s.keptLogs(ctx, req, tail, stream)
	}
	w, nodes, err := s.logNodes(req)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	var readers sync.WaitGroup
	defer readers.Wait()
	defer cancel()
	reader := logReader{read: s.logs, clock: s.node.Clock(), name: req.GetName(), tail: uint32(tail), follow: req.GetFollow(), out: make(chan nodeLines)}
	reading := map[uuid.UUID]context.CancelFunc{}
	first := newFirstLines(tail) // nil once sent
	var shown keptShown          // of the first lines, once they are sent
	readFrom := func(nodes []uuid.UUID) {
		for node, stop := range reading {
			if !slices.Contains(nodes, node) {
				stop()
				delete(reading, node)
				if first != nil {
					first.leave(node)
				}
			}
		}
		for _, node := range nodes {
			if reading[node] != nil {
				continue
			}
			ctx, stop := context.WithCancel(ctx)
			reading[node] = stop
			if first != nil {
				first.wait(node)
			}
			readers.Go(func() { reader.run(ctx, node) })
		}
	}
	readFrom(nodes)

	send := func(lines []*pb.LogLine) error { return s.sendLogs(ctx, stream, lines, false) }
	sendFirst := func() error {
		readCtx, cancel := context.WithTimeout(ctx, firstLinesLimit)
		defer cancel()
		err := first.fill(func(before *timestamppb.Timestamp) (*pb.LogReadResponse, error) {
			return s.readKept(readCtx, &pb.LogReadRequest{Owner: logOwner(w), NodeId: req.NodeId, Before: before})
		})
		// The node's own lines are given whatever is wrong with the kept
		// ones. That they can't be reached is no news; anything else is
		// logged, as no caller is told it.
		away := err != nil
		if away && connect.CodeOf(err) != connect.CodeUnavailable && ctx.Err() == nil {
			s.log.Warn("reading a container's kept logs failed", "container", req.GetName(), "err", err)
		}
		lines, more := first.merged()
		shown = first.keptShown(lines, more)
		first = nil
		return s.sendLogs(ctx, stream, lines, more || away && w.Placement.KeepLogs)
	}

	var late <-chan time.Time // the first lines wait no longer
	if req.GetFollow() {
		late = reader.clock.After(firstLinesLimit)
	}
	alive := reader.clock.NewTicker(logsKeepalive)
	defer alive.Stop()
	look := reader.clock.NewTicker(membership.Interval) // at where the container is assigned
	defer look.Stop()
	for {
		if first != nil && len(first.waiting) == 0 {
			if err := sendFirst(); err != nil {
				return err
			}
			if !req.GetFollow() {
				return nil
			}
		}
		var err error
		select {
		case <-ctx.Done():
			return nil
		case <-late:
			if first != nil {
				err = sendFirst()
			}
		case got := <-reader.out:
			switch {
			case got.err != nil:
				err = got.err
			case first != nil:
				first.add(got)
			default:
				if lines := shown.unsent(got); len(lines) > 0 {
					err = send(lines)
				}
			}
		case <-alive.C():
			if first == nil {
				err = send(nil)
			}
		case <-look.C():
			if _, nodes, err = s.logNodes(req); err == nil {
				readFrom(nodes)
			}
		}
		if err != nil {
			return err
		}
	}
}

// sendLogs sends lines, in messages of at most maxLogLines, each with more,
// once the caller's credential is checked again: one empty message for no
// lines.
func (s workloadsService) sendLogs(ctx context.Context, stream pbconnect.WorkloadsServiceLogsServerStream, lines []*pb.LogLine, more bool) error {
	for {
		n := min(len(lines), maxLogLines)
		if err := authorize(ctx, s.auth, pbconnect.WorkloadsServiceLogsProcedure); err != nil {
			return err
		}
		if err := stream.Send(&pb.WorkloadsServiceLogsResponse{Lines: lines[:n], More: more}); err != nil {
			return err
		}
		if lines = lines[n:]; len(lines) == 0 {
			return nil
		}
	}
}

// keptLogs sends what Logs gives for req, which has before: the last tail of
// the kept lines older than it.
func (s workloadsService) keptLogs(ctx context.Context, req *pb.WorkloadsServiceLogsRequest, tail int, stream pbconnect.WorkloadsServiceLogsServerStream) error {
	if req.GetFollow() {
		return connect.NewError(connect.CodeInvalidArgument, "before gives older lines alone: it can't come with follow")
	}
	if at := req.GetBefore(); at.CheckValid() != nil || !at.AsTime().After(time.Unix(0, 0)) || at.AsTime().After(time.Unix(0, math.MaxInt64)) {
		return connect.NewError(connect.CodeInvalidArgument, "before is not a time from 1970 to 2262")
	}
	w, err := s.container(req.GetName())
	if err != nil {
		return err
	}
	if req.NodeId != nil {
		if _, err := logNode(req); err != nil {
			return err
		}
	}
	first := newFirstLines(tail) // of no node
	if err := first.fill(func(before *timestamppb.Timestamp) (*pb.LogReadResponse, error) {
		return s.readKept(ctx, &pb.LogReadRequest{Owner: logOwner(w), NodeId: req.NodeId, Before: cmp.Or(before, req.GetBefore())})
	}); err != nil {
		return err
	}
	lines, more := first.merged()
	return s.sendLogs(ctx, stream, lines, more)
}

func logOwner(w records.Workload) *pb.LogOwner {
	return &pb.LogOwner{Container: w.Name, Created: timestamppb.New(w.Created)}
}

// container returns the container name. It is NotFound if there is none.
func (s workloadsService) container(name string) (records.Workload, error) {
	w, ok, err := records.WorkloadNamed(s.node.Store(), name)
	if err != nil {
		return records.Workload{}, err
	}
	if !ok {
		return records.Workload{}, noContainer(name)
	}
	return w, nil
}

// logNode is the node that req names.
func logNode(req *pb.WorkloadsServiceLogsRequest) (uuid.UUID, error) {
	node, err := uuid.Parse(req.GetNodeId())
	if err != nil || node.String() != req.GetNodeId() {
		return uuid.Nil, connect.Errorf(connect.CodeInvalidArgument, "node_id %q is not a node ID", req.GetNodeId())
	}
	return node, nil
}

// logNodes returns the container of req, and the nodes whose logs req asks
// for: the one it names, or each that its container is
// assigned to.
func (s workloadsService) logNodes(req *pb.WorkloadsServiceLogsRequest) (w records.Workload, nodes []uuid.UUID, err error) {
	name := req.GetName()
	w, err = s.container(name)
	if err != nil {
		return w, nil, err
	}
	assignments, err := records.Assignments(s.node.Store())
	if err != nil {
		return w, nil, err
	}
	// None while the leader hasn't placed it.
	if i := slices.IndexFunc(assignments, func(a records.Assignment) bool { return a.Name == name }); i >= 0 {
		nodes = assignments[i].Nodes
	}
	if req.NodeId == nil {
		return w, nodes, nil
	}
	node, err := logNode(req)
	if err != nil {
		return w, nil, err
	}
	if !slices.Contains(nodes, node) {
		return w, nil, connect.Errorf(connect.CodeNotFound, "%s doesn't run on that node", name)
	}
	return w, []uuid.UUID{node}, nil
}

// nodeLines is what a logReader hands on.
type nodeLines struct {
	node     uuid.UUID
	lines    []*pb.LogLine // the next, with their node_id
	allFirst bool          // the node's first lines have all been handed on, or it has none to give now
	silent   bool          // the node didn't answer, and is tried again
	err      error         // the node's logs can't be read
}

// logReader reads the logs of the container name on a node, one goroutine
// for each (run), and hands them on to out.
type logReader struct {
	read   func(ctx context.Context, node uuid.UUID, name string, tail uint32, follow bool, send func([]*pb.LogLine) error) error // Config.Logs
	clock  clock.Clock
	name   string
	tail   uint32
	follow bool
	out    chan nodeLines
}

// run reads the logs on node until ctx ends, or, without follow, once. A
// node that is offline, or doesn't have the container, which it may not have
// heard of yet, is tried again every membership.Interval.
func (r logReader) run(ctx context.Context, node uuid.UUID) {
	give := func(l nodeLines) error {
		l.node = node
		for _, line := range l.lines {
			line.NodeId = node.String()
		}
		select {
		case r.out <- l:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	mark := func(m pb.LogMark) *pb.LogLine { return &pb.LogLine{Mark: m} }
	tail := r.tail
	offline := false // and the mark was given
	broken := false  // the node gave lines before the connection to it ended
	for {
		answered := false
		err := r.read(ctx, node, r.name, tail, r.follow, func(lines []*pb.LogLine) error {
			allFirst := len(lines) == 0
			if broken {
				lines = append([]*pb.LogLine{mark(pb.LogMark_LOG_MARK_SKIPPED)}, lines...)
			}
			answered, offline, broken = true, false, false
			return give(nodeLines{lines: lines, allFirst: allFirst})
		})
		if ctx.Err() != nil {
			return
		}
		end := nodeLines{allFirst: true, silent: err != nil && !answered}
		switch {
		case connect.CodeOf(err) == connect.CodeNotFound:
			offline = false
			if answered { // the container left the node: the logs it has next are new ones
				tail, broken = r.tail, false
			}
		case err == nil, errors.Is(err, ErrNodeOffline):
			if answered {
				tail, broken = 0, true // what it has given isn't asked for again
			}
			if err != nil && !offline {
				offline = true
				end.lines = []*pb.LogLine{mark(pb.LogMark_LOG_MARK_NODE_OFFLINE)}
			}
		default:
			end.err = err
		}
		if give(end) != nil || !r.follow || end.err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-r.clock.After(membership.Interval):
		}
	}
}
