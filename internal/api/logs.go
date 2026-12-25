package api

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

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
	// wait for the nodes that haven't answered.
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
	nodes, err := s.logNodes(req)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	var readers sync.WaitGroup
	defer readers.Wait()
	defer cancel()
	reader := logReader{read: s.logs, clock: s.node.Clock(), name: req.GetName(), tail: uint32(tail), follow: req.GetFollow(), out: make(chan nodeLines)}
	reading := map[uuid.UUID]context.CancelFunc{}
	first := &firstLines{tail: tail, waiting: map[uuid.UUID]bool{}, lines: map[uuid.UUID][]*pb.LogLine{}} // nil once sent
	readFrom := func(nodes []uuid.UUID) {
		for node, stop := range reading {
			if !slices.Contains(nodes, node) {
				stop()
				delete(reading, node)
				if first != nil {
					delete(first.waiting, node)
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
				first.waiting[node] = true
			}
			readers.Go(func() { reader.run(ctx, node) })
		}
	}
	readFrom(nodes)

	send := func(lines []*pb.LogLine) error {
		if err := authorize(ctx, s.auth, pbconnect.WorkloadsServiceLogsProcedure); err != nil {
			return err
		}
		return stream.Send(&pb.WorkloadsServiceLogsResponse{Lines: lines})
	}
	sendFirst := func() error {
		lines := first.merged()
		first = nil
		if len(lines) == 0 {
			return send(nil)
		}
		for m := range slices.Chunk(lines, maxLogLines) {
			if err := send(m); err != nil {
				return err
			}
		}
		return nil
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
			case len(got.lines) > 0:
				err = send(got.lines)
			}
		case <-alive.C():
			if first == nil {
				err = send(nil)
			}
		case <-look.C():
			if nodes, err = s.logNodes(req); err == nil {
				readFrom(nodes)
			}
		}
		if err != nil {
			return err
		}
	}
}

// logNodes returns the nodes whose logs req asks for: the one it names, or
// each that its container is assigned to.
func (s workloadsService) logNodes(req *pb.WorkloadsServiceLogsRequest) ([]uuid.UUID, error) {
	name, st := req.GetName(), s.node.Store()
	_, ok, err := records.WorkloadNamed(st, name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, noContainer(name)
	}
	assignments, err := records.Assignments(st)
	if err != nil {
		return nil, err
	}
	var nodes []uuid.UUID // none while the leader hasn't placed it
	if i := slices.IndexFunc(assignments, func(a records.Assignment) bool { return a.Name == name }); i >= 0 {
		nodes = assignments[i].Nodes
	}
	if req.NodeId == nil {
		return nodes, nil
	}
	node, err := uuid.Parse(req.GetNodeId())
	if err != nil || node.String() != req.GetNodeId() {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "node_id %q is not a node ID", req.GetNodeId())
	}
	if !slices.Contains(nodes, node) {
		return nil, connect.Errorf(connect.CodeNotFound, "%s doesn't run on that node", name)
	}
	return []uuid.UUID{node}, nil
}

// nodeLines is what a logReader hands on.
type nodeLines struct {
	node     uuid.UUID
	lines    []*pb.LogLine // the next, with their node_id
	allFirst bool          // the node's first lines have all been handed on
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
		end := nodeLines{allFirst: true}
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

// firstLines gathers the first lines of a stream, of each node its last
// tail lines, until every node has given its own.
type firstLines struct {
	tail    int
	waiting map[uuid.UUID]bool // the nodes that haven't given all of theirs
	lines   map[uuid.UUID][]*pb.LogLine
}

func (f *firstLines) add(got nodeLines) {
	f.lines[got.node] = lastLines(append(f.lines[got.node], got.lines...), f.tail)
	if got.allFirst {
		delete(f.waiting, got.node)
	}
}

// merged returns the last tail of the lines, by time, each node's in the
// order it gave them: a line or a mark with no time goes with the node's
// next line that has one, and after every line if there is none.
func (f *firstLines) merged() []*pb.LogLine {
	type timed struct {
		line *pb.LogLine
		at   time.Time
	}
	var all []timed
	for _, lines := range f.lines {
		own := make([]timed, len(lines))
		next := time.Unix(1<<40, 0) // after any line
		for i, line := range slices.Backward(lines) {
			// A clock set back doesn't change a node's order.
			if t := line.GetTime(); t != nil && t.AsTime().Before(next) {
				next = t.AsTime()
			}
			own[i] = timed{line, next}
		}
		all = append(all, own...)
	}
	// Of equal times, by node: the order is the same at each call.
	slices.SortStableFunc(all, func(a, b timed) int {
		return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.line.GetNodeId(), b.line.GetNodeId()))
	})
	lines := make([]*pb.LogLine, len(all))
	for i, l := range all {
		lines[i] = l.line
	}
	return lastLines(lines, f.tail)
}

// lastLines returns the last n lines of lines, and the marks among them and
// after them.
func lastLines(lines []*pb.LogLine, n int) []*pb.LogLine {
	for i, line := range slices.Backward(lines) {
		if line.GetMark() != pb.LogMark_LOG_MARK_UNSPECIFIED {
			continue
		}
		if n--; n == 0 {
			return lines[i:]
		}
	}
	return lines
}
