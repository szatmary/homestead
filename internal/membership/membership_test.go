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

// The user priorities, for short.
const (
	prefer = pb.Priority_PRIORITY_PREFER
	normal = pb.Priority_PRIORITY_NORMAL
	avoid  = pb.Priority_PRIORITY_AVOID
	never  = pb.Priority_PRIORITY_NEVER
)

// everyone is the member func of a cluster in which every node is an
// approved member with priority NORMAL.
func everyone(uuid.UUID) (pb.Priority, bool) { return normal, true }

// view is a member view that a test sets and changes: the recorded priority
// of each approved member.
type view struct {
	mu         sync.Mutex
	priorities map[uuid.UUID]pb.Priority
}

// members returns a view in which each node of priorities is an approved
// member with its priority.
func members(priorities map[uuid.UUID]pb.Priority) *view {
	return &view{priorities: maps.Clone(priorities)}
}

// member is the view as a Table's member func.
func (v *view) member(id uuid.UUID) (pb.Priority, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	p, ok := v.priorities[id]
	return p, ok
}

// set records priority p for node id, an approved member from now on.
func (v *view) set(id uuid.UUID, p pb.Priority) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.priorities[id] = p
}

// remove makes node id no longer an approved member.
func (v *view) remove(id uuid.UUID) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.priorities, id)
}

// sample is a usage sample with every field set, and a disk unavailable.
var sample = nodeinfo.Sample{
	Usage: nodeinfo.Usage{
		At:         start.Add(-3 * time.Second),
		CPUPercent: 12.5,
		MemUsed:    3 << 30,
		Disks:      []nodeinfo.DiskUsage{{Mount: "/", Available: true, Used: 40 << 30, Total: 100 << 30}, {Mount: "/data", Available: true, Used: 1, Total: 2}, {Mount: "/backup"}},
		GPU:        nodeinfo.GPUUsage{Available: true, Percent: 7.25, MemUsed: new(uint64(512 << 20))},
	},
	Details: nodeinfo.Details{
		MemCache:    new(uint64(5 << 30)),
		MemZFSCache: new(uint64(6 << 30)),
		Sensors: nodeinfo.Sensors{
			CPUCelsius: new(47.5), GPUCelsius: new(41.25),
			FanRPM: []uint32{0, 2071},
			Drives: []nodeinfo.DriveTemperature{{Name: "sda", Celsius: 32}, {Name: "nvme0", Celsius: 34.85}},
		},
		Pools:            []nodeinfo.Pool{{Name: "pool1", Size: new(uint64(160e12)), Allocated: new(uint64(0)), Health: "ONLINE"}, {Name: "pool2", Health: "FAULTED"}},
		PoolsUnavailable: true,
		DiskDetails:      map[string]nodeinfo.DiskDetails{"/": {Free: new(uint64(55 << 30))}, "/data": {Pool: "pool1"}, "/backup": {Pool: "spare"}},
	},
}

// report is the report of a node of capability tier tier that says it is
// eligible or not, with the usage sample.
func report(tier int, eligible bool) Report {
	return Report{Tier: tier, Eligible: eligible, Usage: sample}
}

// idle is the report of a node that does not say it is eligible.
var idle = report(3, false)

// status is this node's status with priority p and the report of tier and
// eligible.
func status(p pb.Priority, tier int, eligible bool) Status {
	return Status{Priority: p, Report: report(tier, eligible)}
}

// worker is the status of a node with priority NEVER.
var worker = status(never, 3, false)

// rankOf is the rank of node id with priority p and tier, as rank.New gives
// it.
func rankOf(t testing.TB, id uuid.UUID, p pb.Priority, tier int) rank.Rank {
	t.Helper()
	r, ranked, err := rank.New(p, tier, id)
	if err != nil {
		t.Fatal(err)
	}
	if !ranked {
		t.Fatalf("priority %v has no rank", p)
	}
	return r
}

// heartbeat is a heartbeat from id with report r, sent at wall.
func heartbeat(id uuid.UUID, r Report, wall time.Time) Heartbeat {
	return Heartbeat{From: id, Report: r, Wall: wall, Port: 7443}
}

// wire is the wire form of hb, which must encode.
func wire(hb Heartbeat) *pb.Heartbeat {
	m, err := encodeHeartbeat(hb)
	if err != nil {
		panic(err)
	}
	return m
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

func (clientFunc) RenewCert(context.Context, *pb.RenewCertRequest) (*pb.RenewCertResponse, error) {
	panic("membership test: a Runner sends only heartbeats, but it called RenewCert")
}

func (clientFunc) Members(context.Context, *pb.MembersRequest) (pbconnect.PeerServiceMembersClientStream, error) {
	panic("membership test: a Runner sends only heartbeats, but it called Members")
}

func (clientFunc) SecretValue(context.Context, *pb.SecretValueRequest) (*pb.SecretValueResponse, error) {
	panic("membership test: a Runner sends only heartbeats, but it called SecretValue")
}

func (clientFunc) Leave(context.Context, *pb.LeaveRequest) (*pb.LeaveResponse, error) {
	panic("membership test: a Runner sends only heartbeats, but it called Leave")
}

func (clientFunc) MoveClusterFoldersOff(context.Context, *pb.MoveClusterFoldersOffRequest) (*pb.MoveClusterFoldersOffResponse, error) {
	panic("membership test: a Runner sends only heartbeats, but it called MoveClusterFoldersOff")
}

func (clientFunc) IssueSetupCode(context.Context, *pb.IssueSetupCodeRequest) (*pb.IssueSetupCodeResponse, error) {
	panic("membership test: a Runner sends only heartbeats, but it called IssueSetupCode")
}

func (clientFunc) Log(context.Context, *pb.PeerLogRequest) (pbconnect.PeerServiceLogClientStream, error) {
	panic("membership test: a Runner sends only heartbeats, but it called Log")
}

func (clientFunc) KeepLog(context.Context, *pb.KeepLogRequest) (*pb.KeepLogResponse, error) {
	panic("membership test: a Runner sends only heartbeats, but it called KeepLog")
}

func (clientFunc) OldImages(context.Context, *pb.OldImagesRequest) (*pb.OldImagesResponse, error) {
	panic("membership test: a Runner sends only heartbeats, but it called OldImages")
}

func (clientFunc) RemoveOldImages(context.Context, *pb.RemoveOldImagesRequest) (*pb.RemoveOldImagesResponse, error) {
	panic("membership test: a Runner sends only heartbeats, but it called RemoveOldImages")
}

func (clientFunc) PullImage(context.Context, *pb.PullImageRequest) (*pb.PullImageResponse, error) {
	panic("membership test: a Runner sends only heartbeats, but it called PullImage")
}

func (clientFunc) ImageDigests(context.Context, *pb.ImageDigestsRequest) (*pb.ImageDigestsResponse, error) {
	panic("membership test: a Runner sends only heartbeats, but it called ImageDigests")
}

func (clientFunc) InstallRelease(context.Context, *pb.InstallReleaseRequest) (pbconnect.PeerServiceInstallReleaseClientStream, error) {
	panic("membership test: a Runner sends only heartbeats, but it called InstallRelease")
}

func (clientFunc) GitSSH(context.Context) (pbconnect.PeerServiceGitSSHClientStream, error) {
	panic("membership test: a Runner sends only heartbeats, but it called GitSSH")
}

func (clientFunc) RecipePushed(context.Context, *pb.RecipePushedRequest) (*pb.RecipePushedResponse, error) {
	panic("membership test: a Runner sends only heartbeats, but it called RecipePushed")
}

func (clientFunc) BuildImage(context.Context) (pbconnect.PeerServiceBuildImageClientStream, error) {
	panic("membership test: a Runner sends only heartbeats, but it called BuildImage")
}

// handlerOf answers as r does, with the caller that the network names, as
// ServeHeartbeat does with the caller that RequireNode names. The network has
// no remote addresses, so it learns none from the call.
func handlerOf(r *Runner) handler {
	return func(_ context.Context, from uuid.UUID, req *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
		hb, unknown, err := decodeHeartbeat(req.GetHeartbeat())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		reply, err := r.answer(from, hb, unknown)
		if err != nil {
			return nil, err
		}
		return &pb.HeartbeatResponse{Heartbeat: wire(reply)}, nil
	}
}

// reply answers every heartbeat with one from id with report r, sent at
// clk's time.
func reply(clk clock.Clock, id uuid.UUID, r Report) *pb.HeartbeatResponse {
	return &pb.HeartbeatResponse{Heartbeat: wire(heartbeat(id, r, clk.Now()))}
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
	tb := NewTable(id, clk, everyone, nodeinfo.NewHistory())
	log := newLogRecorder()
	r := NewRunner(tb, clk, 7443, net.clients(id), func() Status { return s }, tb.SetClusterLevel, slog.New(log))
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
