package storage

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/transport"
)

// serverTest is a storage node serving its StorageService over HTTP/2 to
// two other nodes, a and b. It keeps one record for container db.
type serverTest struct {
	cluster    *testCluster
	storage    *testNode
	a, b       *testNode
	gate       *Gate
	clock      *clock.Fake
	server     *Server
	port       *testPort
	record     uuid.UUID
	created    []string
	markErased bool
}

func newServerTest(t *testing.T) *serverTest {
	t.Helper()
	return newServerTestOver(t, false)
}

// newServerTestOver is newServerTest, its port serving HTTP/3 too if withQUIC.
func newServerTestOver(t *testing.T, withQUIC bool) *serverTest {
	t.Helper()
	c := newTestCluster(t)
	s := &serverTest{cluster: c, storage: c.node(t), a: c.node(t), b: c.node(t), clock: clock.NewFake(time.Now()), record: uuid.New()}
	s.gate = NewGate(s.storage.id, s.clock)
	s.gate.SetLocal(nil)
	s.server = NewServer(s.storage.dir, s.gate, slog.New(slog.DiscardHandler))
	s.port = c.serve(t, s.storage, s.server, withQUIC)
	return s
}

// assign sets the storage node's view: the record, with created, its
// container assigned to node.
func (s *serverTest) assign(node uuid.UUID, created ...string) {
	s.created = created
	s.gate.SetView(View{
		Folders:  map[uuid.UUID]Folder{s.record: {ID: s.record, Container: "db", Created: created, Erase: s.markErased}},
		Assigned: map[string]uuid.UUID{"db": node},
	})
}

// folder is the storage node's folder for path.
func (s *serverTest) folder(path string) string {
	return nodefiles.PairedFolder(s.storage.dir, "db", s.record, path)
}

// made makes the folder of each path, as Prepare does.
func (s *serverTest) made(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.MkdirAll(s.folder(p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

// client is node n's client of the storage node, and a context for its calls.
func (s *serverTest) client(t *testing.T, n *testNode) (pbconnect.StorageServiceClient, context.Context) {
	return s.cluster.storageClient(n, s.port.addr), transport.WithPeer(t.Context(), s.storage.id)
}

// hold opens a Hold from node n until ctx ends, and returns the stream and its
// first message.
func (s *serverTest) hold(t *testing.T, ctx context.Context, n *testNode, paths ...string) (pbconnect.StorageServiceHoldClientStream, *pb.StorageServiceHoldResponse, error) {
	t.Helper()
	return s.holdWith(t, ctx, n, &pb.StorageServiceHoldRequest{RecordId: s.record.String(), Paths: paths})
}

// holdWith opens the Hold req from node n until ctx ends, and returns the
// stream and its first message.
func (s *serverTest) holdWith(t *testing.T, ctx context.Context, n *testNode, req *pb.StorageServiceHoldRequest) (pbconnect.StorageServiceHoldClientStream, *pb.StorageServiceHoldResponse, error) {
	t.Helper()
	client, _ := s.client(t, n)
	stream, err := client.Hold(transport.WithPeer(ctx, s.storage.id), req)
	if err != nil {
		return stream, nil, err
	}
	first, err := stream.Receive()
	return stream, first, err
}

// release has node n let the record go.
func (s *serverTest) release(t *testing.T, n *testNode) {
	t.Helper()
	client, ctx := s.client(t, n)
	if _, err := client.Release(ctx, &pb.StorageServiceReleaseRequest{RecordId: s.record.String()}); err != nil {
		t.Fatal(err)
	}
}

// waitBroken waits until the storage node has seen the stream of the record's
// hold break: it keeps the hold for holdGrace.
func (s *serverTest) waitBroken(t *testing.T) {
	t.Helper()
	eventually(t, "the storage node sees the hold's stream break", func() bool {
		s.gate.mu.Lock()
		defer s.gate.mu.Unlock()
		h := s.gate.holds[s.record]
		return h != nil && !h.brokenAt.IsZero()
	})
}

// create creates file in the /data folder as node n, open to write, and
// returns its handle.
func (s *serverTest) create(t *testing.T, n *testNode, file string) uint64 {
	t.Helper()
	created, err := s.call(t, n, &pb.StorageServiceCallRequest{Folder: "/data", Op: pb.StorageOp_STORAGE_OP_CREATE, Path: file, Flags: writable, Mode: 0o644})
	if err != nil || created.GetErrno() != 0 {
		t.Fatalf("CREATE = %v, %v", created, err)
	}
	return created.GetHandle()
}

// read reads the file open under handle in the /data folder as node n.
func (s *serverTest) read(t *testing.T, n *testNode, handle uint64) (*pb.StorageServiceCallResponse, error) {
	t.Helper()
	return s.call(t, n, &pb.StorageServiceCallRequest{Folder: "/data", Op: pb.StorageOp_STORAGE_OP_READ, Handle: handle, Size: 10})
}

// held opens a Hold from n that the test ends, and fails unless it is held.
func (s *serverTest) held(t *testing.T, n *testNode, paths ...string) (pbconnect.StorageServiceHoldClientStream, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	stream, first, err := s.hold(t, ctx, n, paths...)
	if err != nil || !first.GetHeld() {
		t.Fatalf("Hold = %v, %v; want it held", first, err)
	}
	return stream, cancel
}

// call runs one operation in path's folder as node n.
func (s *serverTest) call(t *testing.T, n *testNode, req *pb.StorageServiceCallRequest) (*pb.StorageServiceCallResponse, error) {
	t.Helper()
	client, ctx := s.client(t, n)
	req.RecordId = s.record.String()
	return client.Call(ctx, req)
}

func wantCode(t *testing.T, what string, err error, code connect.Code) {
	t.Helper()
	if connect.CodeOf(err) != code {
		t.Fatalf("%s = %v, want %v", what, err, code)
	}
}

func TestHoldUnprepared(t *testing.T) {
	s := newServerTest(t)
	s.assign(s.a.id)
	_, _, err := s.hold(t, t.Context(), s.a, "/data")
	wantCode(t, "Hold of a path whose folder isn't made", err, connect.CodeFailedPrecondition)
}

func TestHoldMissingFolder(t *testing.T) {
	s := newServerTest(t)
	s.assign(s.a.id, "/data")
	_, _, err := s.hold(t, t.Context(), s.a, "/data")
	wantCode(t, "Hold of a path whose folder is gone", err, connect.CodeNotFound)
}

func TestHoldNotAssigned(t *testing.T) {
	s := newServerTest(t)
	s.assign(s.a.id, "/data")
	s.made(t, "/data")
	_, _, err := s.hold(t, t.Context(), s.b, "/data")
	wantCode(t, "Hold by a node not assigned", err, connect.CodePermissionDenied)
}

func TestHoldUnavailableUntilLocalKnown(t *testing.T) {
	s := newServerTest(t)
	s.gate = NewGate(s.storage.id, s.clock)
	s.port = s.cluster.serve(t, s.storage, NewServer(s.storage.dir, s.gate, slog.New(slog.DiscardHandler)), false)
	s.assign(s.a.id, "/data")
	s.made(t, "/data")
	_, _, err := s.hold(t, t.Context(), s.a, "/data")
	wantCode(t, "Hold before the node knows what its client holds", err, connect.CodeUnavailable)
}

func TestCallRefusedWithoutHold(t *testing.T) {
	s := newServerTest(t)
	s.assign(s.a.id, "/data")
	s.made(t, "/data")
	lstat := func() *pb.StorageServiceCallRequest {
		return &pb.StorageServiceCallRequest{Folder: "/data", Op: pb.StorageOp_STORAGE_OP_LSTAT, Path: "."}
	}
	_, err := s.call(t, s.a, lstat())
	wantCode(t, "Call by the assigned node before its Hold", err, connect.CodePermissionDenied)

	s.held(t, s.a, "/data")
	if resp, err := s.call(t, s.a, lstat()); err != nil || resp.GetErrno() != 0 {
		t.Fatalf("Call by the holder = %v, %v", resp, err)
	}
	_, err = s.call(t, s.b, lstat())
	wantCode(t, "Call by another node", err, connect.CodePermissionDenied)
}

// A hold its node lets go ends, and closes the files opened under it: its
// node's next Hold is a new hold, even one that asks to resume.
func TestHoldEndClosesHandles(t *testing.T) {
	s := newServerTest(t)
	s.assign(s.a.id, "/data")
	s.made(t, "/data")
	s.held(t, s.a, "/data")
	handle := s.create(t, s.a, "file")
	s.release(t, s.a)

	_, first, err := s.holdWith(t, t.Context(), s.a, &pb.StorageServiceHoldRequest{RecordId: s.record.String(), Paths: []string{"/data"}, Resume: true})
	if err != nil || !first.GetHeld() || first.GetResumed() {
		t.Fatalf("Hold after the release = %v, %v; want a new hold", first, err)
	}
	if read, err := s.read(t, s.a, handle); err != nil || read.GetErrno() != uint32(syscall.EIO) {
		t.Fatalf("READ with a handle from the ended hold = %v, %v; want errno EIO", read, err)
	}
}

// A hold whose stream breaks is kept for holdGrace: a Hold of its node that
// asks to resume takes it up again, with the files opened under it.
func TestHoldResumedKeepsHandles(t *testing.T) {
	s := newServerTest(t)
	s.assign(s.a.id, "/data")
	s.made(t, "/data")
	_, broken := s.held(t, s.a, "/data")
	handle := s.create(t, s.a, "file")
	broken()
	s.waitBroken(t)

	_, first, err := s.holdWith(t, t.Context(), s.a, &pb.StorageServiceHoldRequest{RecordId: s.record.String(), Paths: []string{"/data"}, Resume: true})
	if err != nil || !first.GetHeld() || !first.GetResumed() {
		t.Fatalf("Hold to resume inside the grace = %v, %v; want the hold resumed", first, err)
	}
	if read, err := s.read(t, s.a, handle); err != nil || read.GetErrno() != 0 {
		t.Fatalf("READ with a handle from before the break = %v, %v; want it read", read, err)
	}
}

// A node that asks for a record held by the node it moved from waits, and is
// served at once when that node lets it go.
func TestHoldWaitsForTheOldHolder(t *testing.T) {
	s := newServerTest(t)
	s.assign(s.a.id, "/data")
	s.made(t, "/data")
	s.held(t, s.a, "/data")
	s.assign(s.b.id, "/data")

	stream, first, err := s.hold(t, t.Context(), s.b, "/data")
	if err != nil || first.GetWaitingFor() != s.a.id.String() || first.GetHeld() {
		t.Fatalf("Hold by the new node = %v, %v; want it waiting for %s", first, err, s.a.id)
	}
	s.release(t, s.a)
	next, err := stream.Receive()
	if err != nil || !next.GetHeld() {
		t.Fatalf("after the old holder let go, Hold sent %v, %v; want held", next, err)
	}
}

// While the old holder's hold is kept after its stream broke, the node the
// container moved to waits; it is served once holdGrace has passed.
func TestHoldWaitsOutTheGrace(t *testing.T) {
	s := newServerTest(t)
	s.assign(s.a.id, "/data")
	s.made(t, "/data")
	_, broken := s.held(t, s.a, "/data")
	broken()
	s.waitBroken(t)
	s.assign(s.b.id, "/data")

	stream, first, err := s.hold(t, t.Context(), s.b, "/data")
	if err != nil || first.GetWaitingFor() != s.a.id.String() {
		t.Fatalf("Hold by the new node during the grace = %v, %v; want it waiting for %s", first, err, s.a.id)
	}
	s.clock.Advance(holdGrace)
	if next, err := stream.Receive(); err != nil || !next.GetHeld() {
		t.Fatalf("after the grace, Hold sent %v, %v; want held", next, err)
	}
}

// 30 seconds after the move, the new node is served, and the old one's Hold
// ends, saying why; its calls are refused.
func TestHoldTakenOverAfter30s(t *testing.T) {
	s := newServerTest(t)
	s.assign(s.a.id, "/data")
	s.made(t, "/data")
	streamA, _ := s.held(t, s.a, "/data")
	s.assign(s.b.id, "/data")
	streamB, first, err := s.hold(t, t.Context(), s.b, "/data")
	if err != nil || first.GetWaitingFor() != s.a.id.String() {
		t.Fatalf("Hold by the new node = %v, %v; want it waiting", first, err)
	}

	s.clock.Advance(TakeoverAfter)
	if next, err := streamB.Receive(); err != nil || !next.GetHeld() {
		t.Fatalf("at the takeover moment, the new node's Hold sent %v, %v; want held", next, err)
	}
	_, err = streamA.Receive()
	wantCode(t, "the old node's Hold", err, connect.CodeFailedPrecondition)
	if !strings.Contains(err.Error(), "the container moved to another node") {
		t.Errorf("the old node's Hold ended with %v, want it to say the container moved", err)
	}
	_, err = s.call(t, s.a, &pb.StorageServiceCallRequest{Folder: "/data", Op: pb.StorageOp_STORAGE_OP_LSTAT, Path: "."})
	wantCode(t, "Call by the node taken over", err, connect.CodePermissionDenied)
}

func TestPrepareCreatesOnlyUncreated(t *testing.T) {
	s := newServerTest(t)
	client, ctx := s.client(t, s.a)
	resp, err := client.Prepare(ctx, &pb.StorageServicePrepareRequest{
		RecordId:  s.record.String(),
		Container: "db",
		Paths:     []string{"/gone", "/data", "/data/db"},
		Created:   []string{"/gone"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/gone", "/data", "/data/db"}; !slices.Equal(resp.GetCreated(), want) {
		t.Errorf("Prepare answered %q, want %q", resp.GetCreated(), want)
	}
	if _, err := os.Lstat(s.folder("/gone")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the folder of a path made before, and gone, is %v; want it still gone", err)
	}
	for _, p := range []string{"/data", "/data/db"} {
		info, err := os.Lstat(s.folder(p))
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Errorf("the folder of %s: %v, %v; want a folder of mode 0700", p, info, err)
		}
	}
}

func TestPrepareRefusesBadNames(t *testing.T) {
	s := newServerTest(t)
	client, ctx := s.client(t, s.a)
	good := func() *pb.StorageServicePrepareRequest {
		return &pb.StorageServicePrepareRequest{RecordId: s.record.String(), Container: "db", Paths: []string{"/data"}}
	}
	for name, change := range map[string]func(*pb.StorageServicePrepareRequest){
		"container ../x":         func(r *pb.StorageServicePrepareRequest) { r.Container = "../x" },
		"record not-a-uuid":      func(r *pb.StorageServicePrepareRequest) { r.RecordId = "not-a-uuid" },
		"record in braces":       func(r *pb.StorageServicePrepareRequest) { r.RecordId = "{" + s.record.String() + "}" },
		"path /a/../b":           func(r *pb.StorageServicePrepareRequest) { r.Paths = []string{"/a/../b"} },
		"path /":                 func(r *pb.StorageServicePrepareRequest) { r.Paths = []string{"/"} },
		"path data":              func(r *pb.StorageServicePrepareRequest) { r.Paths = []string{"data"} },
		"created path /x/../../": func(r *pb.StorageServicePrepareRequest) { r.Created = []string{"/x/../.."} },
	} {
		req := good()
		change(req)
		_, err := client.Prepare(ctx, req)
		wantCode(t, "Prepare with "+name, err, connect.CodeInvalidArgument)
	}
	if entries, err := os.ReadDir(s.storage.dir); err != nil || slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == "paired" }) {
		t.Errorf("after the refusals, the data directory holds %v (%v); want no paired folder", entries, err)
	}
}

// The leader asks for an erasure as soon as it has written the mark, which
// reaches the storage node a moment later: the Erase waits for the mark, and
// succeeds on its first try.
func TestEraseWaitsForTheMark(t *testing.T) {
	s := newServerTest(t)
	client, ctx := s.client(t, s.a)
	s.assign(s.a.id, "/data")
	s.made(t, "/data")

	erased := make(chan error, 1)
	go func() {
		_, err := client.Erase(ctx, &pb.StorageServiceEraseRequest{RecordId: s.record.String()})
		erased <- err
	}()
	select {
	case err := <-erased:
		t.Fatalf("Erase before the mark arrived = %v at once; want it to wait for the mark", err)
	case <-time.After(retryPause):
	}
	s.markErased = true
	s.assign(s.a.id, "/data")
	if err := <-erased; err != nil {
		t.Fatalf("Erase, once the mark arrived = %v", err)
	}
	if _, err := os.Lstat(nodefiles.PairedRecordDir(s.storage.dir, "db", s.record)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after Erase, the record's folder is %v; want it gone", err)
	}
}

func TestEraseOnlyMarkedAndFree(t *testing.T) {
	s := newServerTest(t)
	client, ctx := s.client(t, s.a)
	erase := func() error {
		_, err := client.Erase(ctx, &pb.StorageServiceEraseRequest{RecordId: s.record.String()})
		return err
	}
	s.assign(s.a.id, "/data")
	s.made(t, "/data")
	unmarked := make(chan error, 1)
	go func() { unmarked <- erase() }()
	var err error
	eventually(t, "the Erase of a record not marked gives up", func() bool {
		s.clock.Advance(markWait)
		select {
		case err = <-unmarked:
			return true
		default:
			return false
		}
	})
	wantCode(t, "Erase of a record not marked", err, connect.CodeFailedPrecondition)

	s.held(t, s.a, "/data")
	s.markErased = true
	s.assign(s.a.id, "/data")
	wantCode(t, "Erase of a record a node holds", erase(), connect.CodeFailedPrecondition)
	s.release(t, s.a)

	s.gate.SetLocal([]uuid.UUID{s.record})
	wantCode(t, "Erase of a record this node's client holds", erase(), connect.CodeFailedPrecondition)
	s.gate.SetLocal(nil)

	if _, err := os.Lstat(s.folder("/data")); err != nil {
		t.Fatalf("the folder went before the Erase that may delete it: %v", err)
	}
	if err := erase(); err != nil {
		t.Fatalf("Erase of a marked, free record = %v", err)
	}
	if _, err := os.Lstat(nodefiles.PairedRecordDir(s.storage.dir, "db", s.record)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after Erase, the record's folder is %v; want it gone", err)
	}
	if _, err := os.Lstat(filepath.Join(s.storage.dir, "paired")); err != nil {
		t.Errorf("Erase removed the paired folder itself: %v", err)
	}
}
