package membership

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/rank"
)

// start is the fake wall-clock time every test begins at.
var start = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

// Node IDs for tests. A lower ID wins a tie between equal ranks.
var (
	self = uuid.UUID{0x50}
	a    = uuid.UUID{0x10}
	b    = uuid.UUID{0x20}
	c    = uuid.UUID{0x30}
	d    = uuid.UUID{0x40}
)

// everyone is the isMember of a cluster in which every node is a member.
func everyone(uuid.UUID) bool { return true }

// memberSet is a member list that a test changes.
type memberSet struct {
	mu  sync.Mutex
	ids map[uuid.UUID]bool
}

func members(ids ...uuid.UUID) *memberSet {
	s := &memberSet{ids: map[uuid.UUID]bool{}}
	for _, id := range ids {
		s.ids[id] = true
	}
	return s
}

func (s *memberSet) isMember(id uuid.UUID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ids[id]
}

func (s *memberSet) remove(id uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.ids, id)
}

// sample is a usage sample with every field set.
var sample = nodeinfo.Usage{
	At:         start.Add(-3 * time.Second),
	CPUPercent: 12.5,
	MemUsed:    3 << 30,
	Disks:      []nodeinfo.DiskUsage{{Mount: "/", Used: 40 << 30, Total: 100 << 30}, {Mount: "/data", Used: 1, Total: 2}},
	GPU:        nodeinfo.GPUUsage{Available: true, Percent: 7.25, MemUsed: 512 << 20},
}

// ranked is the status of node id with priority p and tier, as rank.New
// gives it.
func ranked(t testing.TB, id uuid.UUID, p pb.Priority, tier int, eligible bool) Status {
	t.Helper()
	r, isRanked, err := rank.New(p, tier, id)
	if err != nil {
		t.Fatal(err)
	}
	if !isRanked {
		t.Fatalf("priority %v has no rank; use worker", p)
	}
	return Status{Rank: r, Ranked: true, Eligible: eligible, Usage: sample}
}

// worker is the status of a node with priority NEVER.
var worker = Status{Usage: sample}

// eligible is ranked for an eligible node.
func eligible(t testing.TB, id uuid.UUID, p pb.Priority, tier int) Status {
	t.Helper()
	return ranked(t, id, p, tier, true)
}

// heartbeat is a heartbeat from id with status s, sent at wall.
func heartbeat(id uuid.UUID, s Status, wall time.Time) Heartbeat {
	return Heartbeat{From: id, Status: s, Wall: wall}
}

// mustHint gives tb the address hint p, which must be a node address.
func mustHint(t testing.TB, tb *Table, p PeerAddr) {
	t.Helper()
	if err := tb.Hint(p); err != nil {
		t.Fatal(err)
	}
}

// closed reports whether ch, from OnChange, has been closed.
func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// patience bounds every wait on another goroutine. A wait that runs out
// fails the test; nothing waits for time to pass.
const patience = 10 * time.Second

// waitFor waits until cond holds, checking it again whenever signal fires.
func waitFor(t *testing.T, signal func() <-chan struct{}, cond func() bool, what string) {
	t.Helper()
	timeout := time.After(patience)
	for {
		fired := signal()
		if cond() {
			return
		}
		select {
		case <-fired:
		case <-timeout:
			t.Fatalf("gave up waiting for %s", what)
		}
	}
}

// receive waits for a value on ch.
func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(patience):
		t.Fatalf("gave up waiting for %s", what)
		panic("unreachable")
	}
}

// handler answers the heartbeats that node from sends to one address.
type handler func(ctx context.Context, from uuid.UUID, req *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error)

// network delivers heartbeats in process, by address. A call to an address
// with no handler fails as a connection error does.
type network struct {
	mu sync.Mutex
	at map[string]handler
}

func newNetwork() *network { return &network{at: map[string]handler{}} }

func (n *network) listen(addr string, h handler) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.at[addr] = h
}

// clients is the clients func of node from's Runner.
func (n *network) clients(from uuid.UUID) func(addr string) pbconnect.PeerServiceClient {
	return func(addr string) pbconnect.PeerServiceClient {
		return clientFunc(func(ctx context.Context, req *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
			n.mu.Lock()
			h := n.at[addr]
			n.mu.Unlock()
			if h == nil {
				return nil, connect.Errorf(connect.CodeUnavailable, "nothing listens at %s", addr)
			}
			return h(ctx, from, req)
		})
	}
}

// clientFunc is a PeerServiceClient made from a function, for heartbeats. A
// Runner sends nothing else, so its other calls panic.
type clientFunc func(ctx context.Context, req *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error)

func (f clientFunc) Heartbeat(ctx context.Context, req *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
	return f(ctx, req)
}

func (clientFunc) Merge(context.Context, *pb.MergeRequest) (*pb.MergeResponse, error) {
	panic("membership test: a Runner sends only heartbeats, but it called Merge")
}

func (clientFunc) PushRecords(context.Context, *pb.PushRecordsRequest) (*pb.PushRecordsResponse, error) {
	panic("membership test: a Runner sends only heartbeats, but it called PushRecords")
}

func (clientFunc) Replicate(context.Context, *pb.ReplicateRequest) (pbconnect.PeerServiceReplicateClientStream, error) {
	panic("membership test: a Runner sends only heartbeats, but it called Replicate")
}

// handlerOf answers as r does, with the caller that the network names, as
// ServeHeartbeat does with the caller that RequireNode names.
func handlerOf(r *Runner) handler {
	return func(_ context.Context, from uuid.UUID, req *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
		return r.serve(from, req)
	}
}

// reply answers every heartbeat with one from id with status s, sent at
// clk's time.
func reply(clk clock.Clock, id uuid.UUID, s Status) *pb.HeartbeatResponse {
	return &pb.HeartbeatResponse{Heartbeat: encodeHeartbeat(heartbeat(id, s, clk.Now()))}
}

// testNode is a node's table and Runner, its log kept for the test.
type testNode struct {
	id     uuid.UUID
	table  *Table
	runner *Runner
	log    *logRecorder
}

// newNode makes node id with status s. If addr is not empty, the node
// answers heartbeats there.
func newNode(net *network, clk clock.Clock, id uuid.UUID, addr string, s Status) *testNode {
	tb := NewTable(id, clk, everyone)
	log := newLogRecorder()
	r := NewRunner(tb, clk, net.clients(id), func() Status { return s }, slog.New(log))
	if addr != "" {
		net.listen(addr, handlerOf(r))
	}
	return &testNode{id: id, table: tb, runner: r, log: log}
}

// start runs the node's Runner in the background. The result of Run arrives
// on the returned channel; cancel ends it.
func (n *testNode) start() (result <-chan error, cancel context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- n.runner.Run(ctx) }()
	return done, cancel
}

// run runs the node's Runner until the test ends, and checks that it then
// returns the context's error.
func (n *testNode) run(t *testing.T) {
	result, cancel := n.start()
	t.Cleanup(func() {
		cancel()
		if err := receive(t, result, "Run to return"); !errors.Is(err, context.Canceled) {
			t.Errorf("Run of node %s returned %v, want context.Canceled", n.id, err)
		}
	})
}

// logRecorder is a slog.Handler that keeps every record, for tests to wait
// on and inspect.
type logRecorder struct {
	mu      sync.Mutex
	records []slog.Record
	changed signal
}

func newLogRecorder() *logRecorder { return &logRecorder{changed: newSignal()} }

func (l *logRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (l *logRecorder) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, r.Clone())
	l.changed.fire()
	return nil
}

func (l *logRecorder) WithAttrs([]slog.Attr) slog.Handler {
	panic("logRecorder: WithAttrs is not supported; log the attributes with each record")
}

func (l *logRecorder) WithGroup(string) slog.Handler {
	panic("logRecorder: WithGroup is not supported")
}

// logged is one record: its level, message, and attributes.
type logged struct {
	level   slog.Level
	message string
	attrs   map[string]slog.Value
}

// all returns the records so far.
func (l *logRecorder) all() []logged {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []logged
	for _, r := range l.records {
		attrs := map[string]slog.Value{}
		r.Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value
			return true
		})
		out = append(out, logged{level: r.Level, message: r.Message, attrs: attrs})
	}
	return out
}

func (l *logRecorder) signal() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.changed.wait()
}

// waitForRecord waits for a record that match accepts, and returns it.
func (l *logRecorder) waitForRecord(t *testing.T, match func(logged) bool, what string) logged {
	t.Helper()
	var found logged
	waitFor(t, l.signal, func() bool {
		i := slices.IndexFunc(l.all(), match)
		if i < 0 {
			return false
		}
		found = l.all()[i]
		return true
	}, what)
	return found
}

func (r logged) String() string {
	keys := slices.Sorted(maps.Keys(r.attrs))
	var s strings.Builder
	fmt.Fprintf(&s, "%s %q", r.level, r.message)
	for _, k := range keys {
		fmt.Fprintf(&s, " %s=%s", k, r.attrs[k])
	}
	return s.String()
}

// kind returns the failure kind a record names, or "".
func (r logged) kind() string {
	v, ok := r.attrs["kind"]
	if !ok {
		return ""
	}
	return v.String()
}
