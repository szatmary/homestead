package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/auth"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// nodeLogs stands in for the logs of one container on the nodes
// (Config.Logs).
type nodeLogs struct {
	mu    sync.Mutex
	nodes map[uuid.UUID]*nodeLog
}

// nodeLog is the container's log on one node, as a test sets it.
type nodeLog struct {
	first []*pb.LogLine      // its lines so far, of which a call gets the last
	err   error              // what a call fails with at once, if set
	next  chan []*pb.LogLine // the lines a call that follows then gives, each as a message; closing it breaks the connection
	tails []uint32           // the tail of each call, in order
}

func newNodeLogs(nodes map[uuid.UUID]*nodeLog) *nodeLogs {
	for _, l := range nodes {
		l.next = make(chan []*pb.LogLine)
	}
	return &nodeLogs{nodes: nodes}
}

func (n *nodeLogs) logs(ctx context.Context, node uuid.UUID, name string, tail uint32, follow bool, send func([]*pb.LogLine) error) error {
	if name != "app1" {
		return fmt.Errorf("the logs of %q were asked for", name)
	}
	n.mu.Lock()
	l := n.nodes[node]
	l.tails = append(l.tails, tail)
	first, err, next := l.first, l.err, l.next
	n.mu.Unlock()
	if err != nil {
		return err
	}
	if first = first[max(0, len(first)-int(tail)):]; len(first) > 0 {
		if err := send(slices.Clone(first)); err != nil {
			return err
		}
	}
	if !follow {
		return nil
	}
	if err := send(nil); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case lines, ok := <-next:
			if !ok {
				return ErrNodeOffline
			}
			if err := send(lines); err != nil {
				return err
			}
		}
	}
}

// change changes the log of node under the lock.
func (n *nodeLogs) change(node uuid.UUID, change func(l *nodeLog)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	change(n.nodes[node])
}

func (n *nodeLogs) tailsOf(node uuid.UUID) []uint32 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.nodes[node].tails)
}

// appLine is a line the app wrote sec seconds after start.
func appLine(sec int, text string) *pb.LogLine {
	return &pb.LogLine{Source: pb.LogSource_LOG_SOURCE_APP, Time: timestamppb.New(start.Add(time.Duration(sec) * time.Second)), Text: text}
}

func podmanLine(text string) *pb.LogLine {
	return &pb.LogLine{Source: pb.LogSource_LOG_SOURCE_PODMAN, Text: text}
}

// logsFixture serves the API of a node whose cluster runs the container
// app1 on each node of nodes, called a, b, and so on, and nothing else.
type logsFixture struct {
	*fakeNode
	logs   *nodeLogs
	auth   *auth.Service
	client pbconnect.WorkloadsServiceClient
	names  map[string]string // the nodes' names, by ID
}

func newLogsFixture(t *testing.T, logs ...*nodeLog) (*logsFixture, []uuid.UUID) {
	t.Helper()
	n := newFakeNode(t)
	x := &logsFixture{fakeNode: n, auth: auth.NewService(openNode{n}, n.clk), names: map[string]string{}}
	byNode := map[uuid.UUID]*nodeLog{}
	var ids []uuid.UUID
	for i, l := range logs {
		id, name := uuid.New(), string(rune('a'+i))
		n.addNode(t, id, name, pb.NodeState_NODE_STATE_APPROVED)
		byNode[id], x.names[id.String()] = l, name
		ids = append(ids, id)
	}
	x.logs = newNodeLogs(byNode)
	create(t, n.service(t), "app1", whoami)
	n.assign(t, "app1", assigned(ids...))
	srv := mountConfig(t, Config{Node: n, Auth: x.auth, Logs: x.logs.logs})
	x.client = pbconnect.NewWorkloadsServiceClient(connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL)))
	return x, ids
}

// openLogs calls Logs with req until the test ends.
func (x *logsFixture) openLogs(t *testing.T, ctx context.Context, req *pb.WorkloadsServiceLogsRequest) pbconnect.WorkloadsServiceLogsClientStream {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	stream, err := x.client.Logs(ctx, req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		stream.Close()
	})
	return stream
}

// shown is lines as "node: text", with a mark's name as its text.
func (x *logsFixture) shown(lines []*pb.LogLine) []string {
	var out []string
	for _, l := range lines {
		text := l.GetText()
		if l.GetMark() != pb.LogMark_LOG_MARK_UNSPECIFIED {
			text = l.GetMark().String()
		}
		out = append(out, x.names[l.GetNodeId()]+": "+text)
	}
	return out
}

// wantLines fails the test unless the next message of stream that has lines
// has want.
func (x *logsFixture) wantLines(t *testing.T, stream pbconnect.WorkloadsServiceLogsClientStream, want ...string) {
	t.Helper()
	for {
		msg, err := stream.Receive()
		if err != nil {
			t.Fatalf("the stream ended with %v, want the lines %q", err, want)
		}
		if len(msg.GetLines()) == 0 {
			continue
		}
		if got := x.shown(msg.GetLines()); !slices.Equal(got, want) {
			t.Fatalf("the message has %q, want %q", got, want)
		}
		return
	}
}

// eventually fails the test unless cond holds within a while.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not in time", what)
		}
	}
}

// callLogs makes a call of Logs and returns all its messages' lines, and
// the error it ended with.
func (x *logsFixture) callLogs(t *testing.T, req *pb.WorkloadsServiceLogsRequest) (messages [][]string, err error) {
	t.Helper()
	stream := x.openLogs(t, t.Context(), req)
	for {
		msg, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return messages, nil
		}
		if err != nil {
			return messages, err
		}
		messages = append(messages, x.shown(msg.GetLines()))
	}
}

func TestLogsUnknownContainer(t *testing.T) {
	x, _ := newLogsFixture(t, &nodeLog{})
	_, err := x.callLogs(t, &pb.WorkloadsServiceLogsRequest{Name: "app2", Follow: true})
	wantCode(t, "Logs of an unknown container", err, connect.CodeNotFound, "no container is called app2")
}

func TestLogsNodeNotAssigned(t *testing.T) {
	x, ids := newLogsFixture(t, &nodeLog{}, &nodeLog{})
	x.assign(t, "app1", assigned(ids[0]))
	req := &pb.WorkloadsServiceLogsRequest{Name: "app1", NodeId: new(ids[1].String())}
	_, err := x.callLogs(t, req)
	wantCode(t, "Logs of a node not assigned", err, connect.CodeNotFound, "app1 doesn't run on that node")
	if len(x.logs.tailsOf(ids[1])) != 0 {
		t.Error("the node was asked")
	}
	req.NodeId = new("b")
	_, err = x.callLogs(t, req)
	wantCode(t, "Logs of no node ID", err, connect.CodeInvalidArgument, "is not a node ID")
}

// tail is the lines in all, 500 if it isn't given, and at most 5000.
func TestLogsTail(t *testing.T) {
	l := &nodeLog{}
	for i := range 5200 {
		l.first = append(l.first, appLine(i, fmt.Sprint(i)))
	}
	x, ids := newLogsFixture(t, l)
	for _, c := range []struct {
		tail uint32
		want []int // the messages' lengths
	}{{0, []int{500}}, {3, []int{3}}, {1200, []int{500, 500, 200}}} {
		messages, err := x.callLogs(t, &pb.WorkloadsServiceLogsRequest{Name: "app1", NodeId: new(ids[0].String()), Tail: c.tail})
		if err != nil {
			t.Fatal(err)
		}
		var got []int
		for _, m := range messages {
			got = append(got, len(m))
		}
		if last := messages[len(messages)-1]; !slices.Equal(got, c.want) || last[len(last)-1] != "a: 5199" {
			t.Errorf("a tail of %d gave messages of %d lines, ending %q; want %d, ending with the last line", c.tail, got, last[len(last)-1], c.want)
		}
	}
	_, err := x.callLogs(t, &pb.WorkloadsServiceLogsRequest{Name: "app1", Tail: 5001})
	wantCode(t, "Logs of too many lines", err, connect.CodeInvalidArgument, "at most 5000")
}

func TestLogsNoFollowEnds(t *testing.T) {
	x, _ := newLogsFixture(t, &nodeLog{first: []*pb.LogLine{appLine(1, "one")}}, &nodeLog{err: ErrNodeOffline})
	messages, err := x.callLogs(t, &pb.WorkloadsServiceLogsRequest{Name: "app1"})
	if err != nil || len(messages) != 1 || !slices.Equal(messages[0], []string{"a: one", "b: LOG_MARK_NODE_OFFLINE"}) {
		t.Errorf("Logs = %q, %v; want one message, of a's line and b offline, and the end", messages, err)
	}

	// A node that doesn't have the container yet has no lines: the one
	// message is empty.
	x, _ = newLogsFixture(t, &nodeLog{err: connect.NewError(connect.CodeNotFound, "not here")})
	if messages, err := x.callLogs(t, &pb.WorkloadsServiceLogsRequest{Name: "app1"}); err != nil || len(messages) != 1 || len(messages[0]) != 0 {
		t.Errorf("Logs with no lines = %q, %v; want one empty message, and the end", messages, err)
	}
}

func TestLogsAllNodes(t *testing.T) {
	x, ids := newLogsFixture(t,
		&nodeLog{first: []*pb.LogLine{podmanLine("pulled"), appLine(2, "two"), appLine(5, "five"), appLine(4, "clock set back")}},
		&nodeLog{first: []*pb.LogLine{appLine(1, "one"), appLine(3, "three"), appLine(6, "six")}})
	stream := x.openLogs(t, t.Context(), &pb.WorkloadsServiceLogsRequest{Name: "app1", Follow: true})
	x.wantLines(t, stream, "b: one", "a: pulled", "a: two", "b: three", "a: five", "a: clock set back", "b: six")
	x.logs.nodes[ids[1]].next <- []*pb.LogLine{appLine(9, "nine")}
	x.wantLines(t, stream, "b: nine")
	x.logs.nodes[ids[0]].next <- []*pb.LogLine{appLine(8, "eight"), {Mark: pb.LogMark_LOG_MARK_RESTARTED}}
	x.wantLines(t, stream, "a: eight", "a: LOG_MARK_RESTARTED")

	messages, err := x.callLogs(t, &pb.WorkloadsServiceLogsRequest{Name: "app1", Tail: 3})
	if want := []string{"a: five", "a: clock set back", "b: six"}; err != nil || len(messages) != 1 || !slices.Equal(messages[0], want) {
		t.Errorf("Logs with a tail of 3 = %q, %v; want %q in all", messages, err, want)
	}
}

func TestLogsOfflineNode(t *testing.T) {
	x, ids := newLogsFixture(t,
		&nodeLog{first: []*pb.LogLine{appLine(1, "one")}},
		&nodeLog{first: []*pb.LogLine{appLine(2, "two")}, err: fmt.Errorf("dial: %w", ErrNodeOffline)})
	a, b := ids[0], ids[1]
	stream := x.openLogs(t, t.Context(), &pb.WorkloadsServiceLogsRequest{Name: "app1", Follow: true})
	x.wantLines(t, stream, "a: one", "b: LOG_MARK_NODE_OFFLINE")
	retried := func(node uuid.UUID, times int) {
		t.Helper()
		eventually(t, "the node is tried again", func() bool {
			x.clk.Advance(membership.Interval)
			return len(x.logs.tailsOf(node)) >= times
		})
	}
	retried(b, 4)
	x.logs.nodes[a].next <- []*pb.LogLine{appLine(3, "three")}
	x.wantLines(t, stream, "a: three") // and no second mark

	x.logs.change(b, func(l *nodeLog) { l.err = nil })
	retried(b, len(x.logs.tailsOf(b))+1)
	x.wantLines(t, stream, "b: two")

	// A connection that breaks: what the node has given isn't given again,
	// and lines may be missing.
	broken := x.logs.nodes[b].next
	x.logs.change(b, func(l *nodeLog) { l.next = make(chan []*pb.LogLine) })
	close(broken)
	x.wantLines(t, stream, "b: LOG_MARK_NODE_OFFLINE")
	retried(b, len(x.logs.tailsOf(b))+1)
	x.wantLines(t, stream, "b: LOG_MARK_SKIPPED")
	if tails := x.logs.tailsOf(b); tails[len(tails)-1] != 0 {
		t.Errorf("the node was asked for a tail of %d once it had given its lines, want 0", tails[len(tails)-1])
	}

	// A node that restarts doesn't know its containers at first: its lines
	// still aren't given again.
	broken = x.logs.nodes[b].next
	x.logs.change(b, func(l *nodeLog) {
		l.next, l.err = make(chan []*pb.LogLine), connect.NewError(connect.CodeNotFound, "not here")
	})
	close(broken)
	x.wantLines(t, stream, "b: LOG_MARK_NODE_OFFLINE")
	retried(b, len(x.logs.tailsOf(b))+2)
	x.logs.change(b, func(l *nodeLog) { l.err = nil })
	retried(b, len(x.logs.tailsOf(b))+1)
	x.wantLines(t, stream, "b: LOG_MARK_SKIPPED")
}

// A node that takes long to answer doesn't hold up the first lines of the
// others.
func TestLogsSlowNode(t *testing.T) {
	x, ids := newLogsFixture(t, &nodeLog{first: []*pb.LogLine{appLine(1, "one")}}, &nodeLog{})
	answer := make(chan struct{})
	inner := x.logs.logs
	srv := mountConfig(t, Config{Node: x.fakeNode, Auth: x.auth, Logs: func(ctx context.Context, node uuid.UUID, name string, tail uint32, follow bool, send func([]*pb.LogLine) error) error {
		if node == ids[1] {
			select {
			case <-answer:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return inner(ctx, node, name, tail, follow, send)
	}})
	x.client = pbconnect.NewWorkloadsServiceClient(connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL)))
	x.logs.nodes[ids[1]].first = []*pb.LogLine{appLine(0, "late")}
	advancing, stop := context.WithCancel(t.Context())
	defer stop()
	go func() {
		for advancing.Err() == nil {
			x.clk.Advance(firstLinesLimit)
			time.Sleep(time.Millisecond)
		}
	}()
	stream := x.openLogs(t, t.Context(), &pb.WorkloadsServiceLogsRequest{Name: "app1", Follow: true})
	x.wantLines(t, stream, "a: one")
	close(answer)
	x.wantLines(t, stream, "b: late")
}

// A stream follows the container to the nodes it is assigned to since, and
// ends once it is removed.
func TestLogsFollowsTheAssignment(t *testing.T) {
	x, ids := newLogsFixture(t, &nodeLog{first: []*pb.LogLine{appLine(1, "one")}}, &nodeLog{first: []*pb.LogLine{appLine(2, "two")}})
	x.assign(t, "app1", assigned(ids[0]))
	stream := x.openLogs(t, t.Context(), &pb.WorkloadsServiceLogsRequest{Name: "app1", Follow: true})
	x.wantLines(t, stream, "a: one")
	x.assign(t, "app1", assigned(ids[1]))
	x.clk.Advance(membership.Interval)
	x.wantLines(t, stream, "b: two")
	if err := x.Delete(store.Key{Kind: store.KindWorkload, ID: "app1"}); err != nil {
		t.Fatal(err)
	}
	x.clk.Advance(membership.Interval)
	_, err := stream.Receive()
	wantCode(t, "Logs once the container is removed", err, connect.CodeNotFound, "no container is called app1")
}

func TestLogsStopsWhenTokenRevoked(t *testing.T) {
	x, ids := newLogsFixture(t, &nodeLog{first: []*pb.LogLine{appLine(1, "one")}})
	k, value, err := secrets.SealRecord(testDataKey, secrets.SecretAdminPassword, []byte("a hash"))
	if err != nil {
		t.Fatal(err)
	}
	if err := x.Write(k, value); err != nil {
		t.Fatal(err)
	}
	token, rec, err := x.auth.CreateToken("reader", auth.ScopeRead)
	if err != nil {
		t.Fatal(err)
	}
	ctx, info := connect.NewClientContext(t.Context())
	info.RequestHeader().Set("Authorization", "Bearer "+token)
	stream := x.openLogs(t, ctx, &pb.WorkloadsServiceLogsRequest{Name: "app1", Follow: true})
	x.wantLines(t, stream, "a: one")
	if err := x.Delete(store.Key{Kind: store.KindToken, ID: rec.GetId()}); err != nil {
		t.Fatal(err)
	}
	x.logs.nodes[ids[0]].next <- []*pb.LogLine{appLine(2, "two")}
	msg, err := stream.Receive()
	if err == nil {
		t.Fatalf("a message came once the token was revoked: %v", msg)
	}
	wantCode(t, "Logs once the token is revoked", err, connect.CodeUnauthenticated, "")
}
