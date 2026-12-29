package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/storage"
)

// patience is how long a test waits for what happens in the background.
const patience = 20 * time.Second

// eventually fails the test unless done holds within patience.
func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %v", what, patience)
		}
	}
}

// testNodes is the services of several nodes, wired as their daemons wire
// them: a call of one node's services to another node goes, through a fake
// of the daemons' forwarders (forwarder), straight to that node's services,
// with the calling node named. It records every call it forwards.
type testNodes struct {
	port *http.Client // calls a node's services, as its daemon does

	mu      sync.Mutex
	running map[uuid.UUID]string // each node's services' address, while they run
	calls   []forwarded
	// slowApply is how long each read of an Apply stream's calls waits.
	slowApply time.Duration
}

// forwarded is one call that one node's services made to another's.
type forwarded struct {
	procedure string
	from, to  uuid.UUID
}

func newTestNodes() *testNodes {
	return &testNodes{port: testPortClient(), running: map[uuid.UUID]string{}}
}

// testNode is one node's services, which a test runs.
type testNode struct {
	id     uuid.UUID
	dir    string
	client pbconnect.ServicesServiceClient
	addr   string
	stop   func() // stops the services, and waits for them to end
}

// start runs node id's services, which keep their data in dir, until the
// test ends or stop is called.
func (n *testNodes) start(t *testing.T, id uuid.UUID, dir string) *testNode {
	t.Helper()
	return n.startLogging(t, id, dir, slog.New(slog.DiscardHandler))
}

// startLogging is start, with services that log to log.
func (n *testNodes) startLogging(t *testing.T, id uuid.UUID, dir string, log *slog.Logger) *testNode {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(t)
	cfg.DataDir, cfg.Log = dir, log
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, ln, cfg, testLink(forwarder{nodes: n, from: id})) }()
	n.mu.Lock()
	n.running[id] = ln.Addr().String()
	n.mu.Unlock()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			n.mu.Lock()
			delete(n.running, id)
			n.mu.Unlock()
			cancel()
			if err := <-done; err != nil {
				t.Errorf("serve of node %s returned %v once its context ended, want nil", id, err)
			}
		})
	}
	t.Cleanup(stop)
	addr := "https://" + ln.Addr().String()
	return &testNode{
		id: id, dir: dir, addr: addr, stop: stop,
		client: pbconnect.NewServicesServiceClient(connect.NewClient(connecthttp.NewTransport(n.port, addr))),
	}
}

// called reports whether the services of node from called procedure on
// node to's.
func (n *testNodes) called(from, to uuid.UUID, procedure string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Contains(n.calls, forwarded{procedure: procedure, from: from, to: to})
}

// forwarder is the daemon of node from, as its services call other nodes
// through it: it checks the token, and sends each call to the services of
// the node the call names, naming from as the caller, as that node's daemon
// would.
type forwarder struct {
	nodes *testNodes
	from  uuid.UUID
}

func (f forwarder) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get(TokenHeader) != testToken {
		return nil, errors.New("test daemon: the services' call carries no token, or the wrong one")
	}
	to, err := uuid.Parse(req.Header.Get(TargetNodeHeader))
	if err != nil {
		return nil, fmt.Errorf("test daemon: the services' call names no node: %w", err)
	}
	f.nodes.mu.Lock()
	addr, ok := f.nodes.running[to]
	slow := f.nodes.slowApply
	f.nodes.calls = append(f.nodes.calls, forwarded{procedure: req.URL.Path, from: f.from, to: to})
	f.nodes.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("test daemon: node %s's services don't run", to)
	}
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host, out.Host = "https", addr, ""
	out.Header.Del(TargetNodeHeader)
	out.Header.Set(CallerNodeHeader, f.from.String())
	if slow > 0 && req.URL.Path == pbconnect.MirrorServiceApplyProcedure && out.Body != nil {
		out.Body = slowBody{ReadCloser: out.Body, delay: slow}
	}
	return f.nodes.port.Transport.RoundTrip(out)
}

// slowBody waits delay before each read.
type slowBody struct {
	io.ReadCloser
	delay time.Duration
}

func (b slowBody) Read(p []byte) (int, error) {
	time.Sleep(b.delay)
	return b.ReadCloser.Read(p)
}

// The Cluster folder these tests keep: /data in the container app1,
// created at testCreated.
const (
	testContainer = "app1"
	testPath      = "/data"
)

var testCreated = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// testFolder is /data in app1, created at testCreated, in charge on owner
// at generation, kept on copies, used by callers.
func testFolder(owner uuid.UUID, generation uint64, copies, callers []uuid.UUID) *pb.ServicesClusterFolder {
	return &pb.ServicesClusterFolder{
		Container: testContainer, Path: testPath, ShareId: records.ClusterShareID(testContainer, testPath).String(),
		Owner: owner.String(), Generation: generation, Copies: ids(copies), Callers: ids(callers),
		Created: timestamppb.New(testCreated),
	}
}

func ids(nodes []uuid.UUID) []string {
	var out []string
	for _, id := range nodes {
		out = append(out, id.String())
	}
	return out
}

// setClusterFolders tells n's services the Cluster folders, which must be taken.
func (n *testNode) setClusterFolders(t *testing.T, folders ...*pb.ServicesClusterFolder) {
	t.Helper()
	if _, err := n.client.SetClusterFolders(t.Context(), &pb.SetClusterFoldersRequest{SelfNode: n.id.String(), Folders: folders}); err != nil {
		t.Fatal(err)
	}
}

// position returns n's services' position of the copy of /data in app1.
func (n *testNode) position(t *testing.T) *pb.HeartbeatMirror {
	t.Helper()
	return n.positionOf(t, testContainer, testPath)
}

// positionOf returns n's services' position of the copy of the Cluster
// folder path of container, or nil if they report none.
func (n *testNode) positionOf(t *testing.T, container, path string) *pb.HeartbeatMirror {
	t.Helper()
	resp, err := n.client.Status(t.Context(), &pb.ServicesStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range resp.GetPositions() {
		if p.GetContainer() == container && p.GetFolder() == path {
			return p
		}
	}
	return nil
}

// file returns what n's copy of /data in app1 holds in name, or "" if it
// holds no such file.
func (n *testNode) file(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(nodefiles.ClusterFolder(n.dir, testContainer, testPath), name))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// shareClient is a client of n's ShareService, as caller calls it through
// its daemon and n's.
func (n *testNode) shareClient(caller uuid.UUID) pbconnect.ShareServiceClient {
	port := testPortClient()
	port.Transport = callerHeader{caller: caller, next: port.Transport}
	return pbconnect.NewShareServiceClient(connect.NewClient(connecthttp.NewTransport(port, n.addr)))
}

// callerHeader names caller in each call, as a daemon names the node that
// called it; uuid.Nil names none.
type callerHeader struct {
	caller uuid.UUID
	next   http.RoundTripper
}

func (h callerHeader) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	if h.caller != uuid.Nil {
		req.Header.Set(CallerNodeHeader, h.caller.String())
	}
	return h.next.RoundTrip(req)
}

// shareSession is caller's session of /data in app1 on a node's services.
type shareSession struct {
	t       *testing.T
	client  pbconnect.ShareServiceClient
	session string
	number  uint64
}

// openShare opens caller's session of /data in app1 on n, once n's copy in
// charge serves it, and asks for the services' notice as they stop, which
// they wait for, as the storage-client does.
func (n *testNode) openShare(t *testing.T, caller uuid.UUID) *shareSession {
	t.Helper()
	s := &shareSession{t: t, client: n.shareClient(caller)}
	eventually(t, "the copy in charge opens a session", func() bool {
		resp, err := s.client.Open(t.Context(), &pb.ShareServiceOpenRequest{ShareId: records.ClusterShareID(testContainer, testPath).String()})
		if connect.CodeOf(err) == connect.CodeNotFound {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		s.session = resp.GetSession()
		return true
	})
	go func() {
		// Not t.Context(): the services stop as the test cleans up, after it.
		_, _ = s.client.AwaitStop(context.Background(), &pb.ShareServiceAwaitStopRequest{ShareId: records.ClusterShareID(testContainer, testPath).String(), Session: s.session})
	}()
	return s
}

// call runs req in the session, which must succeed.
func (s *shareSession) call(req *pb.FileCallRequest) *pb.FileCallResponse {
	s.t.Helper()
	s.number++
	resp, err := s.client.Call(s.t.Context(), &pb.ShareServiceCallRequest{
		ShareId: records.ClusterShareID(testContainer, testPath).String(), Session: s.session, Call: req, Number: s.number,
	})
	if err != nil {
		s.t.Fatal(err)
	}
	if errno := resp.GetResult().GetErrno(); errno != 0 {
		s.t.Fatalf("%v %s: %v", req.GetOp(), req.GetPath(), syscall.Errno(errno))
	}
	return resp.GetResult()
}

// write makes the file name hold data, and returns its handle, open.
func (s *shareSession) write(name, data string) uint64 {
	s.t.Helper()
	fh := s.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: name, Flags: &pb.FileOpenFlags{Write: true}, Mode: 0o600}).GetHandle()
	s.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Data: []byte(data)})
	return fh
}

// writeFile makes the file name hold data, and closes it.
func (s *shareSession) writeFile(name, data string) {
	s.t.Helper()
	s.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: s.write(name, data)})
}

// read returns what the file name holds, through the session.
func (s *shareSession) read(name string) string {
	s.t.Helper()
	fh := s.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: name, Flags: &pb.FileOpenFlags{}}).GetHandle()
	defer s.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: fh})
	return string(s.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_READ, Handle: fh, Size: 1 << 16}).GetData())
}

// holds waits until n's copy holds data in name.
func (n *testNode) holds(t *testing.T, name, data string) {
	t.Helper()
	eventually(t, fmt.Sprintf("node %s's copy holds %s", n.id, name), func() bool { return n.file(t, name) == data })
}

// A Cluster folder's copies live in the services of every leader-eligible
// node of its list: a write through the copy in charge reaches the other
// two.
func TestEveryLeaderEligibleNodeKeepsACopy(t *testing.T) {
	nodes := newTestNodes()
	a, b, c := nodes.start(t, uuid.New(), t.TempDir()), nodes.start(t, uuid.New(), t.TempDir()), nodes.start(t, uuid.New(), t.TempDir())
	worker := uuid.New()
	folder := testFolder(a.id, 1, []uuid.UUID{a.id, b.id, c.id}, []uuid.UUID{worker})
	for _, n := range []*testNode{a, b, c} {
		n.setClusterFolders(t, folder)
	}
	a.openShare(t, worker).writeFile("notes.txt", "kept on three nodes")
	a.holds(t, "notes.txt", "kept on three nodes")
	b.holds(t, "notes.txt", "kept on three nodes")
	c.holds(t, "notes.txt", "kept on three nodes")
}

// A sync through the copy in charge returns once another copy has applied
// it, however slowly the copies' streams go.
func TestFsyncWaitsForOneOtherCopy(t *testing.T) {
	nodes := newTestNodes()
	nodes.slowApply = 300 * time.Millisecond
	a, b, c := nodes.start(t, uuid.New(), t.TempDir()), nodes.start(t, uuid.New(), t.TempDir()), nodes.start(t, uuid.New(), t.TempDir())
	worker := uuid.New()
	folder := testFolder(a.id, 1, []uuid.UUID{a.id, b.id, c.id}, []uuid.UUID{worker})
	for _, n := range []*testNode{a, b, c} {
		n.setClusterFolders(t, folder)
	}
	s := a.openShare(t, worker)
	eventually(t, "the copy in charge reaches another copy", func() bool {
		p := a.position(t)
		return p != nil && !p.GetNotSynced()
	})
	fh := s.write("notes.txt", "synced")
	began := time.Now()
	s.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: fh})
	if took := time.Since(began); took < nodes.slowApply {
		t.Errorf("FSYNC returned after %v, before another copy could apply it, after %v", took, nodes.slowApply)
	}
	position := a.position(t)
	if position.GetNotSynced() {
		t.Fatalf("the copy in charge's position is %v, want it synced with another copy", position)
	}
	applied := max(b.position(t).GetApplied(), c.position(t).GetApplied())
	if applied < position.GetApplied() {
		t.Errorf("as FSYNC returned, the other copies had applied call %d at most, want call %d, the FSYNC", applied, position.GetApplied())
	}
}

// A new copy in charge first takes what it lacks from the previous one's
// log: the calls made while it was away.
func TestNewCopyInChargeTakesOverFromTheLog(t *testing.T) {
	nodes := newTestNodes()
	a, b, c := nodes.start(t, uuid.New(), t.TempDir()), nodes.start(t, uuid.New(), t.TempDir()), nodes.start(t, uuid.New(), t.TempDir())
	worker := uuid.New()
	copies := []uuid.UUID{a.id, b.id, c.id}
	folder := testFolder(a.id, 1, copies, []uuid.UUID{worker})
	for _, n := range []*testNode{a, b, c} {
		n.setClusterFolders(t, folder)
	}
	s := a.openShare(t, worker)
	s.writeFile("before.txt", "before")
	b.holds(t, "before.txt", "before")
	b.stop()
	s.writeFile("away.txt", "while b was away")
	c.holds(t, "away.txt", "while b was away")

	b = nodes.start(t, b.id, b.dir)
	moved := testFolder(b.id, 2, copies, []uuid.UUID{worker})
	moved.Previous = a.id.String()
	for _, n := range []*testNode{a, b, c} {
		n.setClusterFolders(t, moved)
	}
	if got := b.openShare(t, worker).read("away.txt"); got != "while b was away" {
		t.Errorf("the new copy in charge holds %q in away.txt, want %q", got, "while b was away")
	}
	if !nodes.called(b.id, a.id, pbconnect.MirrorServiceLogProcedure) {
		t.Error("the new copy in charge never read the previous one's log")
	}
	if nodes.called(b.id, a.id, pbconnect.MirrorServiceListingProcedure) {
		t.Error("the new copy in charge compared itself with the previous one, rather than take its log")
	}
}

// A copy in charge that breaks, as a call can't be logged, opens anew once
// it can, with a log of its own: a new session of the folder works, and
// its writes reach the other copy.
func TestBrokenCopyInChargeOpensAnew(t *testing.T) {
	nodes := newTestNodes()
	lines := &logtest.Lines{}
	a := nodes.startLogging(t, uuid.New(), t.TempDir(), slog.New(lines))
	b := nodes.start(t, uuid.New(), t.TempDir())
	worker := uuid.New()
	folder := testFolder(a.id, 1, []uuid.UUID{a.id, b.id}, []uuid.UUID{worker})
	a.setClusterFolders(t, folder)
	b.setClusterFolders(t, folder)
	s := a.openShare(t, worker)
	s.writeFile("before.txt", "before")
	b.holds(t, "before.txt", "before")
	before := a.position(t).GetLogNumber()

	// The log can't start a segment: its folder is moved, and a file takes
	// its name. Writes fill the segment it has until one can't be logged.
	logDir := nodefiles.ClusterLog(a.dir, testContainer, testPath)
	if err := os.Rename(logDir, logDir+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	lines.Take()
	fh := s.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "big.bin", Flags: &pb.FileOpenFlags{Write: true}, Mode: 0o600}).GetHandle()
	data := make([]byte, 1<<20) // the most a WRITE carries, as the kernel sends
	// seen keeps the lines a logged since the log broke.
	var seen []string
	logged := func(prefix string) func() bool {
		return func() bool {
			seen = append(seen, lines.Take()...)
			return slices.ContainsFunc(seen, func(l string) bool { return strings.HasPrefix(l, prefix) })
		}
	}
	broke := logged("ERROR storage: a Cluster folder's call wasn't logged")
	for i := 0; !broke(); i++ {
		if i == 64 {
			t.Fatal("64 MiB of writes, and none broke the copy in charge")
		}
		s.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: int64(i * len(data)), Data: data})
	}
	eventually(t, "the copy in charge lets go of the broken copy", logged("WARN services: a Cluster folder's copy in charge can't log its calls"))
	if err := errors.Join(os.Remove(logDir), os.Rename(logDir+".moved", logDir)); err != nil {
		t.Fatal(err)
	}

	eventually(t, "the copy in charge opens anew, with a new log", func() bool { return a.position(t).GetLogNumber() > before })
	a.openShare(t, worker).writeFile("after.txt", "after")
	b.holds(t, "after.txt", "after")
}

// A node made a worker removes its services, and keeps their data; made
// leader-eligible again, its copy catches up from the log of the copy in
// charge, rather than starting empty.
func TestReturningCopyCatchesUp(t *testing.T) {
	nodes := newTestNodes()
	a, b, c := nodes.start(t, uuid.New(), t.TempDir()), nodes.start(t, uuid.New(), t.TempDir()), nodes.start(t, uuid.New(), t.TempDir())
	worker := uuid.New()
	folder := testFolder(a.id, 1, []uuid.UUID{a.id, b.id, c.id}, []uuid.UUID{worker})
	for _, n := range []*testNode{a, b, c} {
		n.setClusterFolders(t, folder)
	}
	s := a.openShare(t, worker)
	s.writeFile("before.txt", "before")
	c.holds(t, "before.txt", "before")

	withoutC := testFolder(a.id, 1, []uuid.UUID{a.id, b.id}, []uuid.UUID{worker})
	a.setClusterFolders(t, withoutC)
	b.setClusterFolders(t, withoutC)
	c.stop()
	s.writeFile("away.txt", "while c was a worker")
	b.holds(t, "away.txt", "while c was a worker")

	c = nodes.start(t, c.id, c.dir)
	for _, n := range []*testNode{a, b, c} {
		n.setClusterFolders(t, folder)
	}
	c.holds(t, "away.txt", "while c was a worker")
	if got := c.file(t, "before.txt"); got != "before" {
		t.Errorf("the returning copy holds %q in before.txt, want %q", got, "before")
	}
	if nodes.called(c.id, a.id, pbconnect.MirrorServiceListingProcedure) {
		t.Error("the returning copy was compared with the copy in charge, rather than catch up from its log")
	}
}

// Only the nodes the container is assigned to may open sessions of its
// Cluster folder; a call that names no calling node is refused too.
func TestCallsFromNodesNotRunningTheContainerAreRefused(t *testing.T) {
	nodes := newTestNodes()
	a := nodes.start(t, uuid.New(), t.TempDir())
	worker := uuid.New()
	a.setClusterFolders(t, testFolder(a.id, 1, []uuid.UUID{a.id}, []uuid.UUID{worker}))
	a.openShare(t, worker)
	open := &pb.ShareServiceOpenRequest{ShareId: records.ClusterShareID(testContainer, testPath).String()}
	if _, err := a.shareClient(uuid.New()).Open(t.Context(), open); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("Open from a node not running the container = %v, want PermissionDenied", err)
	}
	if _, err := a.shareClient(uuid.Nil).Open(t.Context(), open); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("Open naming no calling node = %v, want InvalidArgument", err)
	}
}

// SetClusterFolders refuses folders that break the rules, and a node other than
// the one the services run for.
func TestSetClusterFoldersChecksWhatItIsTold(t *testing.T) {
	nodes := newTestNodes()
	a := nodes.start(t, uuid.New(), t.TempDir())
	other := uuid.New()
	valid := func() *pb.ServicesClusterFolder { return testFolder(a.id, 1, []uuid.UUID{a.id, other}, nil) }
	for _, tc := range []struct {
		name   string
		folder func(*pb.ServicesClusterFolder)
	}{
		{"a container name with a slash", func(f *pb.ServicesClusterFolder) { f.Container = "../app1" }},
		{"a relative path", func(f *pb.ServicesClusterFolder) { f.Path = "data" }},
		{"the root", func(f *pb.ServicesClusterFolder) { f.Path = "/" }},
		{"another folder's share ID", func(f *pb.ServicesClusterFolder) {
			f.ShareId = records.ClusterShareID(testContainer, "/other").String()
		}},
		{"an owner not among the copies", func(f *pb.ServicesClusterFolder) { f.Owner = uuid.NewString() }},
		{"generation 0", func(f *pb.ServicesClusterFolder) { f.Generation = 0 }},
		{"the owner as its own previous", func(f *pb.ServicesClusterFolder) { f.Previous = f.Owner }},
		{"a previous gone with none named", func(f *pb.ServicesClusterFolder) { f.PreviousGone = true }},
		{"a copy twice", func(f *pb.ServicesClusterFolder) { f.Copies = append(f.Copies, f.Owner) }},
		{"a caller not in canonical form", func(f *pb.ServicesClusterFolder) { f.Callers = []string{strings.ToUpper(other.String())} }},
		{"no owner", func(f *pb.ServicesClusterFolder) {
			f.Owner = uuid.Nil.String()
			f.Copies = append(f.Copies, uuid.Nil.String())
		}},
		{"no previous", func(f *pb.ServicesClusterFolder) { f.Previous = uuid.Nil.String() }},
		{"no node as a copy", func(f *pb.ServicesClusterFolder) { f.Copies = append(f.Copies, uuid.Nil.String()) }},
		{"no node as a caller", func(f *pb.ServicesClusterFolder) { f.Callers = []string{uuid.Nil.String()} }},
		{"no creation", func(f *pb.ServicesClusterFolder) { f.Created = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := valid()
			tc.folder(f)
			_, err := a.client.SetClusterFolders(t.Context(), &pb.SetClusterFoldersRequest{SelfNode: a.id.String(), Folders: []*pb.ServicesClusterFolder{f}})
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Errorf("SetClusterFolders = %v, want InvalidArgument", err)
			}
		})
	}
	t.Run("no node as self", func(t *testing.T) {
		_, err := a.client.SetClusterFolders(t.Context(), &pb.SetClusterFoldersRequest{SelfNode: uuid.Nil.String(), Folders: []*pb.ServicesClusterFolder{valid()}})
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("SetClusterFolders = %v, want InvalidArgument", err)
		}
	})
	for _, tc := range []struct {
		name   string
		erased []*pb.ServicesErased
	}{
		{"an erased container with a slash", []*pb.ServicesErased{{Container: "../app1", Created: timestamppb.New(testCreated)}}},
		{"an erased container with no creation", []*pb.ServicesErased{{Container: testContainer}}},
		{"an erased creation twice", []*pb.ServicesErased{{Container: "app2", Created: timestamppb.New(testCreated)}, {Container: "app2", Created: timestamppb.New(testCreated)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := a.client.SetClusterFolders(t.Context(), &pb.SetClusterFoldersRequest{SelfNode: a.id.String(), Folders: []*pb.ServicesClusterFolder{valid()}, Erased: tc.erased})
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Errorf("SetClusterFolders = %v, want InvalidArgument", err)
			}
		})
	}
	for name, pinned := range map[string]*pb.ServicesPinnedImage{
		"a pinned image of no repository": {Repository: "Team/App", Digest: digestOf(nil)},
		"a pinned image with no digest":   {Repository: "team/app", Digest: "latest"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := a.client.SetClusterFolders(t.Context(), &pb.SetClusterFoldersRequest{SelfNode: a.id.String(), PinnedImages: []*pb.ServicesPinnedImage{pinned}})
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Errorf("SetClusterFolders = %v, want InvalidArgument", err)
			}
		})
	}
	t.Run("folders of a container made at different times", func(t *testing.T) {
		second := valid()
		second.Path, second.ShareId = "/config", records.ClusterShareID(testContainer, "/config").String()
		second.Created = timestamppb.New(testCreated.Add(time.Hour))
		_, err := a.client.SetClusterFolders(t.Context(), &pb.SetClusterFoldersRequest{SelfNode: a.id.String(), Folders: []*pb.ServicesClusterFolder{valid(), second}})
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("SetClusterFolders = %v, want InvalidArgument", err)
		}
	})
	t.Run("a folder twice", func(t *testing.T) {
		_, err := a.client.SetClusterFolders(t.Context(), &pb.SetClusterFoldersRequest{SelfNode: a.id.String(), Folders: []*pb.ServicesClusterFolder{valid(), valid()}})
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("SetClusterFolders = %v, want InvalidArgument", err)
		}
	})
	t.Run("folders of a container that disagree", func(t *testing.T) {
		second := valid()
		second.Path, second.ShareId, second.Generation = "/config", records.ClusterShareID(testContainer, "/config").String(), 2
		_, err := a.client.SetClusterFolders(t.Context(), &pb.SetClusterFoldersRequest{SelfNode: a.id.String(), Folders: []*pb.ServicesClusterFolder{valid(), second}})
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("SetClusterFolders = %v, want InvalidArgument", err)
		}
	})
	a.setClusterFolders(t, valid())
	_, err := a.client.SetClusterFolders(t.Context(), &pb.SetClusterFoldersRequest{SelfNode: other.String()})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("SetClusterFolders naming another node = %v, want FailedPrecondition", err)
	}
}

// A copy still listed that was down comes back as a plain copy, not in
// charge, and takes the calls it missed from the log of the copy in
// charge, rather than being compared with it.
func TestCopyBackFromDownCatchesUp(t *testing.T) {
	nodes := newTestNodes()
	a, b, c := nodes.start(t, uuid.New(), t.TempDir()), nodes.start(t, uuid.New(), t.TempDir()), nodes.start(t, uuid.New(), t.TempDir())
	worker := uuid.New()
	folder := testFolder(a.id, 1, []uuid.UUID{a.id, b.id, c.id}, []uuid.UUID{worker})
	for _, n := range []*testNode{a, b, c} {
		n.setClusterFolders(t, folder)
	}
	s := a.openShare(t, worker)
	s.writeFile("before.txt", "before")
	b.holds(t, "before.txt", "before")
	b.stop()
	s.writeFile("away.txt", "while b was down")
	c.holds(t, "away.txt", "while b was down")

	b = nodes.start(t, b.id, b.dir)
	b.setClusterFolders(t, folder)
	b.holds(t, "away.txt", "while b was down")
	if got := b.file(t, "before.txt"); got != "before" {
		t.Errorf("the copy back from down holds %q in before.txt, want %q", got, "before")
	}
	if nodes.called(b.id, a.id, pbconnect.MirrorServiceListingProcedure) {
		t.Error("the copy back from down was compared with the copy in charge, rather than take its log")
	}
}

// The services stop only once each copy in charge they let go of has
// closed cleanly, its log drained to the copies connected: even one a
// SetClusterFolders let go of just before.
func TestStopWaitsForTheCopiesLetGo(t *testing.T) {
	nodes := newTestNodes()
	nodes.slowApply = 100 * time.Millisecond
	a, b := nodes.start(t, uuid.New(), t.TempDir()), nodes.start(t, uuid.New(), t.TempDir())
	worker := uuid.New()
	folder := testFolder(a.id, 1, []uuid.UUID{a.id, b.id}, []uuid.UUID{worker})
	a.setClusterFolders(t, folder)
	b.setClusterFolders(t, folder)
	s := a.openShare(t, worker)
	eventually(t, "the copy in charge reaches the other copy", func() bool {
		p := a.position(t)
		return p != nil && !p.GetNotSynced()
	})
	for i := range 5 {
		s.writeFile(fmt.Sprintf("file%d.txt", i), "written")
	}
	a.setClusterFolders(t)
	a.stop()
	if got := b.file(t, "file4.txt"); got != "written" {
		t.Errorf("as the services stopped, the other copy held %q in file4.txt, want %q: the copy let go of hadn't drained its log", got, "written")
	}
}

// madeAgain is folder as the container made again under its name, at
// created, names it.
func madeAgain(folder *pb.ServicesClusterFolder, created time.Time) *pb.ServicesClusterFolder {
	again := proto.Clone(folder).(*pb.ServicesClusterFolder)
	again.Created = timestamppb.New(created)
	return again
}

// setClusterFoldersErased tells n's services the Cluster folders, and the
// creations of containers removed with their data, which must be taken.
func (n *testNode) setClusterFoldersErased(t *testing.T, erased []*pb.ServicesErased, folders ...*pb.ServicesClusterFolder) {
	t.Helper()
	if _, err := n.client.SetClusterFolders(t.Context(), &pb.SetClusterFoldersRequest{SelfNode: n.id.String(), Folders: folders, Erased: erased}); err != nil {
		t.Fatal(err)
	}
}

// wantMarked fails the test unless n's copies of app1's Cluster folders are
// there, marked with created: a claim as of it finds them its own.
func (n *testNode) wantMarked(t *testing.T, created time.Time) {
	t.Helper()
	dir := nodefiles.ClusterFoldersDir(n.dir, testContainer)
	if _, err := os.Lstat(dir); err != nil {
		t.Fatalf("node %s's copies of app1: %v", n.id, err)
	}
	claim, err := storage.ClaimFolders(dir, created, nil)
	if err != nil || claim != storage.Claimed {
		t.Errorf("node %s's copies of app1 aren't marked with %v: a claim as of it is %v, %v", n.id, created, claim, err)
	}
}

// copiesGone reports whether n's copies of app1's Cluster folders, and
// their logs, are gone.
func (n *testNode) copiesGone() bool {
	for _, dir := range []string{nodefiles.ClusterFoldersDir(n.dir, testContainer), nodefiles.ClusterLogDir(n.dir, testContainer)} {
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

// The services delete their copies of the Cluster folders of a container
// removed with its data, and their logs, as SetClusterFolders names its creation
// erased, once they have let them go: on every node that keeps them. A
// folder SetClusterFolders no longer names, as before the daemon has its records,
// or one of another creation, stays.
func TestErasedContainersCopiesAreDeleted(t *testing.T) {
	nodes := newTestNodes()
	a, b := nodes.start(t, uuid.New(), t.TempDir()), nodes.start(t, uuid.New(), t.TempDir())
	worker := uuid.New()
	folder := testFolder(a.id, 1, []uuid.UUID{a.id, b.id}, []uuid.UUID{worker})
	a.setClusterFolders(t, folder)
	b.setClusterFolders(t, folder)
	a.openShare(t, worker).writeFile("old.txt", "the removed container's")
	b.holds(t, "old.txt", "the removed container's")

	other := []*pb.ServicesErased{{Container: testContainer, Created: timestamppb.New(testCreated.Add(-time.Hour))}}
	for _, n := range []*testNode{a, b} {
		n.setClusterFolders(t)
		n.setClusterFoldersErased(t, other)
	}
	time.Sleep(retryPause) // a deletion would have come by now
	for _, n := range []*testNode{a, b} {
		if got := n.file(t, "old.txt"); got != "the removed container's" {
			t.Errorf("node %s's copy, not erased, holds %q in old.txt, want it kept", n.id, got)
		}
	}

	erased := []*pb.ServicesErased{{Container: testContainer, Created: timestamppb.New(testCreated)}}
	for _, n := range []*testNode{a, b} {
		n.setClusterFoldersErased(t, erased)
	}
	for _, n := range []*testNode{a, b} {
		eventually(t, fmt.Sprintf("node %s deletes its copies of the erased container", n.id), n.copiesGone)
	}
}

// A container made again under its name, after the earlier one was
// removed with its data, gets fresh copies of its Cluster folders: none of
// the earlier one's files. Its copies wait while the earlier one's are
// still there, as their deletion fails, and never take them.
func TestContainerMadeAgainGetsFreshCopies(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root deletes any file: the test needs a deletion that fails")
	}
	nodes := newTestNodes()
	lines := &logtest.Lines{}
	a := nodes.startLogging(t, uuid.New(), t.TempDir(), slog.New(lines))
	b := nodes.start(t, uuid.New(), t.TempDir())
	worker := uuid.New()
	folder := testFolder(a.id, 1, []uuid.UUID{a.id, b.id}, []uuid.UUID{worker})
	a.setClusterFolders(t, folder)
	b.setClusterFolders(t, folder)
	a.openShare(t, worker).writeFile("old.txt", "the earlier container's")
	b.holds(t, "old.txt", "the earlier container's")

	later := testCreated.Add(24 * time.Hour)
	again := madeAgain(folder, later)
	again.Generation = 2
	erased := []*pb.ServicesErased{{Container: testContainer, Created: timestamppb.New(testCreated)}}
	stuck := filepath.Join(nodefiles.ClusterLogDir(a.dir, testContainer), "stuck")
	if err := os.Mkdir(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stuck, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stuck, 0o500); err != nil { // a's deletion of the earlier copies fails
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(stuck, 0o700) })
	a.setClusterFoldersErased(t, erased, again)
	b.setClusterFoldersErased(t, erased, again)
	var failed, waits bool
	eventually(t, "a's deletion fails, and its copy in charge waits for it", func() bool {
		for _, l := range lines.Take() {
			failed = failed || strings.HasPrefix(l, "WARN services: deleting the Cluster copies of a container removed with its data failed")
			waits = waits || strings.HasPrefix(l, "INFO ") && strings.Contains(l, errOldCopiesErased.Error())
		}
		return failed && waits
	})
	open := &pb.ShareServiceOpenRequest{ShareId: records.ClusterShareID(testContainer, testPath).String()}
	if _, err := a.shareClient(worker).Open(t.Context(), open); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Open while the earlier container's copies are there = %v, want NotFound: no copy in charge", err)
	}
	a.wantMarked(t, testCreated)
	if got := a.file(t, "old.txt"); got != "the earlier container's" {
		t.Errorf("the copies waiting hold %q in old.txt, want the earlier container's, untouched", got)
	}

	if err := os.Chmod(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	a.setClusterFoldersErased(t, erased, again) // the deletion tried again works
	s := a.openShare(t, worker)
	s.writeFile("new.txt", "the container made again")
	b.holds(t, "new.txt", "the container made again")
	for _, n := range []*testNode{a, b} {
		if got := n.file(t, "old.txt"); got != "" {
			t.Errorf("node %s's fresh copy holds %q in old.txt, want no such file", n.id, got)
		}
		n.wantMarked(t, later)
	}
}

// A container made again under its name, after the earlier one was removed
// keeping its data, takes the copies the earlier one kept, as a daemon
// takes its Local folders.
func TestContainerMadeAgainTakesTheCopiesKept(t *testing.T) {
	nodes := newTestNodes()
	a, b := nodes.start(t, uuid.New(), t.TempDir()), nodes.start(t, uuid.New(), t.TempDir())
	worker := uuid.New()
	folder := testFolder(a.id, 1, []uuid.UUID{a.id, b.id}, []uuid.UUID{worker})
	a.setClusterFolders(t, folder)
	b.setClusterFolders(t, folder)
	a.openShare(t, worker).writeFile("kept.txt", "kept")
	b.holds(t, "kept.txt", "kept")

	later := testCreated.Add(24 * time.Hour)
	again := madeAgain(folder, later)
	again.Generation = 2
	a.setClusterFolders(t, again)
	b.setClusterFolders(t, again)
	s := a.openShare(t, worker)
	if got := s.read("kept.txt"); got != "kept" {
		t.Errorf("the container made again reads %q in kept.txt, want the copy kept", got)
	}
	s.writeFile("new.txt", "the container made again")
	b.holds(t, "new.txt", "the container made again")
	a.wantMarked(t, later)
	b.wantMarked(t, later)
}

// Services that stop end the streams other nodes' copies in charge keep
// to them: the copy in charge hears the copy there closed, not a stream
// cut short.
func TestStoppingServicesEndTheirStreams(t *testing.T) {
	nodes := newTestNodes()
	lines := &logtest.Lines{}
	a := nodes.startLogging(t, uuid.New(), t.TempDir(), slog.New(lines))
	b := nodes.start(t, uuid.New(), t.TempDir())
	worker := uuid.New()
	folder := testFolder(a.id, 1, []uuid.UUID{a.id, b.id}, []uuid.UUID{worker})
	a.setClusterFolders(t, folder)
	b.setClusterFolders(t, folder)
	a.openShare(t, worker).writeFile("notes.txt", "kept on two nodes")
	b.holds(t, "notes.txt", "kept on two nodes")
	lines.Take()
	b.stop()
	var gone string
	eventually(t, "the copy in charge hears the other copy is gone", func() bool {
		for _, l := range lines.Take() {
			if strings.HasPrefix(l, "WARN storage: a Cluster folder's mirror isn't connected") {
				gone = l
			}
		}
		return gone != ""
	})
	if !strings.Contains(gone, "closed") || strings.Contains(gone, "protocol error") {
		t.Errorf("the copy in charge heard %q, want the other copy closed, not a stream cut short", gone)
	}
}

// The services look for the copies of a container removed with its data as
// SetClusterFolders names its creations erased anew, not at every
// SetClusterFolders, as the daemon calls it every round: a folder of an erased
// creation that turns up while the creations named stay the same is left for
// the next change. (No copies are made so: those of an erased creation are made
// only by a copy open as of it, and they are looked for as it closes. The
// folder put there by hand stands for every look saved.)
func TestErasedCopiesAreLookedForOncePerChange(t *testing.T) {
	nodes := newTestNodes()
	a := nodes.start(t, uuid.New(), t.TempDir())
	erased := []*pb.ServicesErased{{Container: testContainer, Created: timestamppb.New(testCreated)}}
	a.setClusterFoldersErased(t, erased)
	if _, err := storage.ClaimClusterCopies(a.dir, testContainer, testCreated, nil); err != nil {
		t.Fatal(err)
	}
	a.setClusterFoldersErased(t, erased)
	if a.copiesGone() {
		t.Fatal("a SetClusterFolders naming the same erased creations looked for their copies again")
	}

	again := append(erased, &pb.ServicesErased{Container: testContainer, Created: timestamppb.New(testCreated.Add(time.Hour))})
	a.setClusterFoldersErased(t, again)
	if !a.copiesGone() {
		t.Error("a SetClusterFolders naming another erased creation left the copies")
	}
}
