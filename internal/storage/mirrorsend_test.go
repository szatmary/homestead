package storage

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// slowMirror is a mirror's MirrorService that applies nothing: it answers
// that its copy has applied nothing, and acknowledges each request's last
// call after delay.
type slowMirror struct {
	pbconnect.UnimplementedMirrorServiceHandler
	delay time.Duration

	mu       sync.Mutex
	encoding string // the Connect-Content-Encoding of the last stream
}

func (s *slowMirror) Apply(_ context.Context, stream pbconnect.MirrorServiceApplyServerStream) error {
	if _, err := stream.Receive(); err != nil {
		return err
	}
	if err := stream.Send(&pb.MirrorServiceApplyResponse{}); err != nil {
		return err
	}
	for {
		req, err := stream.Receive()
		if err != nil {
			return nil
		}
		time.Sleep(s.delay)
		if ops := req.GetOps(); len(ops) > 0 {
			if err := stream.Send(&pb.MirrorServiceApplyResponse{Applied: ops[len(ops)-1].GetSeq()}); err != nil {
				return err
			}
		}
	}
}

// recordEncoding is a wrap for serveServices that records the
// Connect-Content-Encoding of each Apply stream in s.
func (s *slowMirror) recordEncoding(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == pbconnect.MirrorServiceApplyProcedure {
			s.mu.Lock()
			s.encoding = req.Header.Get("Connect-Content-Encoding")
			s.mu.Unlock()
		}
		next.ServeHTTP(w, req)
	})
}

// mirroredTest is the owner's Cluster folder, mirrored to the nodes mirrors
// lists.
func mirroredTest(t *testing.T, owner *testNode, mirrors ...*pb.StorageMirror) *mirroredFolder {
	t.Helper()
	f, _ := ownedFolder(t, owner, t.TempDir(), slog.New(slog.DiscardHandler), mirrors...)
	return f
}

// ownedFolder opens node owner's copy of the Cluster folder, of generation 1,
// in its data directory dir, mirrored to mirrors, as its mount does, logging
// to log. It is closed as the test ends, unless close closed it first.
func ownedFolder(t *testing.T, owner *testNode, dir string, log *slog.Logger, mirrors ...*pb.StorageMirror) (f *mirroredFolder, close func() error) {
	t.Helper()
	f, err := openOwned(owner, dir, log, &pb.StorageClusterFolder{Generation: 1, Mirrors: mirrors}, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	close = sync.OnceValue(f.close)
	t.Cleanup(func() {
		if err := close(); err != nil {
			t.Error(err)
		}
	})
	return f, close
}

// openOwned opens node owner's copy of the Cluster folder at mirroredPath of
// mirroredContainer, in its data directory dir, as its mount does with
// synced, which names neither owner nor path: owner owns it. It keeps time
// by clk.
func openOwned(owner *testNode, dir string, log *slog.Logger, clusterFolder *pb.StorageClusterFolder, clk clock.Clock) (*mirroredFolder, error) {
	at := nodefiles.ClusterFolder(dir, mirroredContainer, mirroredPath)
	if err := os.MkdirAll(at, 0o700); err != nil {
		return nil, err
	}
	files, err := openFolder(at, newHandleSource(), slog.New(slog.DiscardHandler))
	if err != nil {
		return nil, err
	}
	clusterFolder = proto.CloneOf(clusterFolder)
	clusterFolder.Paths, clusterFolder.OwnerId = []string{mirroredPath}, owner.id.String()
	f, err := openMirroredFolder(files, nodefiles.ClusterLog(dir, mirroredContainer, mirroredPath), mirroredContainer, mirroredPath, clusterFolder,
		owner.h3Client(), context.Background(), clk, log, func() {})
	if err != nil {
		return nil, errors.Join(err, files.close())
	}
	return f, nil
}

// clusterFile creates a file in f and writes to it, and returns its handle.
func clusterFile(t *testing.T, f *mirroredFolder) uint64 {
	t.Helper()
	resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "file", Flags: writable, Mode: 0o600})
	if resp.GetErrno() != 0 {
		t.Fatalf("CREATE: %v", syscall.Errno(resp.GetErrno()))
	}
	if resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: resp.GetHandle(), Data: []byte("data")}); resp.GetErrno() != 0 {
		t.Fatalf("WRITE: %v", syscall.Errno(resp.GetErrno()))
	}
	return resp.GetHandle()
}

func TestSyncWaitsForASlowMirror(t *testing.T) {
	c := newTestCluster(t)
	owner, mirror := c.node(t), c.node(t)
	slow := &slowMirror{delay: 300 * time.Millisecond}
	port := c.serveServices(t, "127.0.0.1:0", mirror, func(rpc *connect.Server) { pbconnect.RegisterMirrorServiceHandler(rpc, slow) }, slow.recordEncoding)
	f := mirroredTest(t, owner, &pb.StorageMirror{NodeId: mirror.id.String(), Address: port.addr})
	eventually(t, "the mirror is connected", func() bool { return !f.position().GetNotSynced() })
	fh := clusterFile(t, f)
	began := time.Now()
	if resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: fh}); resp.GetErrno() != 0 {
		t.Fatalf("FSYNC: %v", syscall.Errno(resp.GetErrno()))
	}
	if took := time.Since(began); took < slow.delay {
		t.Fatalf("FSYNC returned after %v, before the mirror acknowledged it, after %v", took, slow.delay)
	}
	if got := f.position(); got.GetNotSynced() || got.GetLast() != 3 {
		t.Fatalf("the position is %v, want call 3 logged, synced", got)
	}
}

func TestSyncReturnsAloneWithEveryMirrorDown(t *testing.T) {
	c := newTestCluster(t)
	owner := c.node(t)
	// A node that isn't there, and one whose address isn't known.
	f := mirroredTest(t, owner,
		&pb.StorageMirror{NodeId: uuid.NewString(), Address: "127.0.0.1:9"},
		&pb.StorageMirror{NodeId: uuid.NewString()})
	fh := clusterFile(t, f)
	began := time.Now()
	if resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: fh}); resp.GetErrno() != 0 {
		t.Fatalf("FSYNC: %v", syscall.Errno(resp.GetErrno()))
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("FSYNC with every mirror down took %v", took)
	}
	if got := f.position(); !got.GetNotSynced() {
		t.Fatalf("the position is %v, want it not synced", got)
	}
}

func TestMirrorStreamIsZstd(t *testing.T) {
	c := newTestCluster(t)
	owner, mirror := c.node(t), c.node(t)
	slow := &slowMirror{}
	port := c.serveServices(t, "127.0.0.1:0", mirror, func(rpc *connect.Server) { pbconnect.RegisterMirrorServiceHandler(rpc, slow) }, slow.recordEncoding)
	f := mirroredTest(t, owner, &pb.StorageMirror{NodeId: mirror.id.String(), Address: port.addr})
	eventually(t, "the mirror is connected", func() bool { return !f.position().GetNotSynced() })
	slow.mu.Lock()
	defer slow.mu.Unlock()
	if slow.encoding != "zstd" {
		t.Fatalf("the stream's Connect-Content-Encoding is %q, want zstd", slow.encoding)
	}
}

// TestMirroredFolderKeepsTheMirrorsCopySame streams to a real mirror, which
// keeps a copy the same as the owner's, and trims the log to what it
// applied: past a full segment.
func TestMirroredFolderKeepsTheMirrorsCopySame(t *testing.T) {
	m := newMirrorTest(t, 1)
	f := mirroredTest(t, m.owner, &pb.StorageMirror{NodeId: m.mirror.id.String(), Address: m.port.addr})
	eventually(t, "the mirror is connected", func() bool { return !f.position().GetNotSynced() })
	fh := clusterFile(t, f)
	if resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "dir", Mode: 0o750}); resp.GetErrno() != 0 {
		t.Fatalf("MKDIR: %v", syscall.Errno(resp.GetErrno()))
	}
	data := make([]byte, MaxCallBytes)
	for i := range mirrorSegmentBytes/MaxCallBytes + 1 {
		if resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: int64(i * MaxCallBytes), Data: data}); resp.GetErrno() != 0 {
			t.Fatalf("WRITE: %v", syscall.Errno(resp.GetErrno()))
		}
	}
	if resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: fh}); resp.GetErrno() != 0 {
		t.Fatalf("FSYNC: %v", syscall.Errno(resp.GetErrno()))
	}
	wantSameTree(t, f.folder.root.Name(), m.copyDir())
	eventually(t, "the log is trimmed", func() bool {
		_, err := f.log.from(1)
		return err != nil
	})
}

// mirrorOf is m's mirror, as its owner's mount names it.
func mirrorOf(m *mirrorTest) *pb.StorageMirror {
	return &pb.StorageMirror{NodeId: m.mirror.id.String(), Address: m.port.addr}
}

// TestOwnerContinuesItsLogOnlyAfterACleanClose opens the owner's folder
// again after a clean close, which continues its log, and the mirror takes
// the calls after; and again as a crash would leave it, which begins a new
// log, with a new ID and the next number, so the mirror, which holds the old
// log's calls, differs, and applies nothing of the new. The owner's
// position and the mirror's name the log by its number.
func TestOwnerContinuesItsLogOnlyAfterACleanClose(t *testing.T) {
	m := newMirrorTest(t, 1)
	dir := t.TempDir()
	lines := &logtest.Lines{}
	f, closeF := ownedFolder(t, m.owner, dir, slog.New(lines), mirrorOf(m))
	eventually(t, "the mirror is connected", func() bool { return !f.position().GetNotSynced() })
	mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "first", Mode: 0o755})
	mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNCDIR, Path: "."})
	id, last := f.log.id, f.log.last()
	if got := f.position(); got.GetLogNumber() != 1 || got.GetLast() != last {
		t.Fatalf("the owner's first log is at %v, want log 1 up to %d", got, last)
	}
	m.wantPosition(t, CopyPosition{Owner: m.owner.id, Generation: 1, LogNumber: 1, Applied: last})
	if err := closeF(); err != nil {
		t.Fatal(err)
	}

	f, closeF = ownedFolder(t, m.owner, dir, slog.New(lines), mirrorOf(m))
	if f.log.id != id || f.log.number != 1 || f.log.last() != last {
		t.Fatalf("after a clean close, the log is %s, number %d, up to %d; want %s, 1, up to %d", f.log.id, f.log.number, f.log.last(), id, last)
	}
	eventually(t, "the mirror is connected again", func() bool { return !f.position().GetNotSynced() })
	mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "second", Mode: 0o755})
	mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNCDIR, Path: "."})
	wantSameTree(t, f.folder.root.Name(), m.copyDir())
	lines.Want(t)

	crashed := snapshot(t, positionPath(dir))
	id = f.log.id
	if err := closeF(); err != nil {
		t.Fatal(err)
	}
	crashed()
	f, _ = ownedFolder(t, m.owner, dir, slog.New(lines), mirrorOf(m))
	if f.log.id == id || f.log.number != 2 || f.log.last() != 0 || f.log.fromEmpty {
		t.Fatalf("after a crash, the log is %s, number %d, up to %d, from empty %v; want a new ID, 2, no call, not from empty", f.log.id, f.log.number, f.log.last(), f.log.fromEmpty)
	}
	if got := lines.Take(); len(got) != 1 || !strings.Contains(got[0], "log begins anew") || !strings.Contains(got[0], "closed cleanly") {
		t.Errorf("logged %q, want one line that the log begins anew, as the folder wasn't closed cleanly", got)
	}
	mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "third", Mode: 0o755})
	eventually(t, "the mirror differs", func() bool { return m.server.Positions()[0].Differs })
	if got := f.position(); !got.GetNotSynced() {
		t.Errorf("the owner's position is %v, want it not synced", got)
	}
	if _, err := os.Lstat(filepath.Join(m.copyDir(), "third")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the new log's call reached the copy that differs: %v", err)
	}
}

// TestOwnerOpensAfterAPowerCutDuringATrim opens the owner's folder whose
// log a trim had cut to its last segment, after a power cut tore that
// segment's tail: as a crash left it, and as a clean close did, which a
// disk could lose too. Each begins a new log.
func TestOwnerOpensAfterAPowerCutDuringATrim(t *testing.T) {
	dir := t.TempDir()
	c := newTestCluster(t)
	owner := c.node(t)
	f, closeF := ownedFolder(t, owner, dir, slog.New(slog.DiscardHandler))
	fh := mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "file", Flags: writable, Mode: 0o600}).GetHandle()
	data := make([]byte, MaxCallBytes)
	for i := range mirrorSegmentBytes/MaxCallBytes + 2 {
		mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: int64(i * MaxCallBytes), Data: data})
	}
	if err := f.log.trim(f.log.last() - 1); err != nil {
		t.Fatal(err)
	}
	logDir := nodefiles.ClusterLog(dir, mirroredContainer, mirroredPath)
	tear := func(l *mirrorLog) {
		t.Helper()
		s := l.segments[len(l.segments)-1]
		if err := os.Truncate(filepath.Join(logDir, segmentName(s.first)), s.size-3); err != nil {
			t.Fatal(err)
		}
	}
	crashed := snapshot(t, positionPath(dir))
	old := f.log
	if err := closeF(); err != nil {
		t.Fatal(err)
	}
	crashed()
	tear(old)
	f, closeF = ownedFolder(t, owner, dir, slog.New(slog.DiscardHandler))
	if f.log.id == old.id || f.log.last() != 0 {
		t.Fatalf("after a power cut, the log is %s up to %d, want a new ID, no call", f.log.id, f.log.last())
	}

	mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "dir", Mode: 0o755})
	old = f.log
	if err := closeF(); err != nil {
		t.Fatal(err)
	}
	tear(old)
	f, _ = ownedFolder(t, owner, dir, slog.New(slog.DiscardHandler))
	if f.log.id == old.id || f.log.last() != 0 {
		t.Fatalf("after a clean close whose log was torn, the log is %s up to %d, want a new ID, no call", f.log.id, f.log.last())
	}
}

// TestMirrorPastTheCapStaysDown has a mirror whose copy lacks calls the log
// no longer keeps: its sender never connects, so the folder stays not
// synced, and says so once, not at each retry.
func TestMirrorPastTheCapStaysDown(t *testing.T) {
	c := newTestCluster(t)
	owner, mirror := c.node(t), c.node(t)
	lines := &logtest.Lines{}
	f, _ := ownedFolder(t, owner, t.TempDir(), slog.New(lines))
	fh := mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "file", Flags: writable, Mode: 0o600}).GetHandle()
	data := make([]byte, MaxCallBytes)
	for i := range mirrorSegmentBytes/MaxCallBytes + 1 {
		mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: int64(i * MaxCallBytes), Data: data})
	}
	if err := f.log.trim(f.log.last()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.log.from(1); !errors.Is(err, errTrimmed) {
		t.Fatalf("from(1) after the trim = %v, want errTrimmed", err)
	}
	// A mirror whose copy has applied nothing.
	behind := &slowMirror{}
	port := c.serveServices(t, "127.0.0.1:0", mirror, func(rpc *connect.Server) { pbconnect.RegisterMirrorServiceHandler(rpc, behind) }, behind.recordEncoding)
	f.setMirrors([]*pb.StorageMirror{{NodeId: mirror.id.String(), Address: port.addr}})
	for until := time.Now().Add(retryPause*2 + retryPause/2); time.Now().Before(until); time.Sleep(10 * time.Millisecond) {
		if got := f.position(); !got.GetNotSynced() {
			t.Fatalf("the position is %v, want it not synced throughout", got)
		}
	}
	got := lines.Take()
	if len(got) != 1 || !strings.Contains(got[0], "isn't connected") || !strings.Contains(got[0], "no longer keeps") {
		t.Fatalf("logged %q, want one line that the mirror isn't connected, as the log no longer keeps its calls", got)
	}
}

// gatedMirror is a mirror's MirrorService whose copy has applied nothing, as
// one returning after a while away: it takes the owner's calls, and
// acknowledges each request's last only once open is closed.
type gatedMirror struct {
	pbconnect.UnimplementedMirrorServiceHandler
	open   chan struct{}
	hellos atomic.Int32 // the streams it has taken
}

func (g *gatedMirror) Apply(_ context.Context, stream pbconnect.MirrorServiceApplyServerStream) error {
	if _, err := stream.Receive(); err != nil {
		return err
	}
	g.hellos.Add(1)
	if err := stream.Send(&pb.MirrorServiceApplyResponse{}); err != nil {
		return err
	}
	for {
		req, err := stream.Receive()
		if err != nil {
			return nil
		}
		<-g.open
		if ops := req.GetOps(); len(ops) > 0 {
			if err := stream.Send(&pb.MirrorServiceApplyResponse{Applied: ops[len(ops)-1].GetSeq()}); err != nil {
				return err
			}
		}
	}
}

// TestSyncDoesntWaitForAMirrorThatReplays has a mirror return to a log that
// holds calls its copy lacks: until it has applied the log's last call as of
// its return, it counts for no sync, so a sync returns once the owner's copy
// is synced, and the folder reads not synced. Once it has, a sync waits for
// it again.
func TestSyncDoesntWaitForAMirrorThatReplays(t *testing.T) {
	c := newTestCluster(t)
	owner, mirror := c.node(t), c.node(t)
	f, _ := ownedFolder(t, owner, t.TempDir(), slog.New(slog.DiscardHandler))
	fh := mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "file", Flags: writable, Mode: 0o600}).GetHandle()
	data := make([]byte, MaxCallBytes)
	for i := range mirrorSegmentBytes/MaxCallBytes + 1 {
		mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: int64(i * MaxCallBytes), Data: data})
		mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: fh})
	}
	gated := &gatedMirror{open: make(chan struct{})}
	port := c.serveServices(t, "127.0.0.1:0", mirror, func(rpc *connect.Server) { pbconnect.RegisterMirrorServiceHandler(rpc, gated) }, identityWrap)
	f.setMirrors([]*pb.StorageMirror{{NodeId: mirror.id.String(), Address: port.addr}})
	eventually(t, "the mirror took the stream", func() bool { return gated.hellos.Load() == 1 })

	clusterFolder := make(chan struct{})
	go func() {
		defer close(clusterFolder)
		mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: fh})
	}()
	select {
	case <-clusterFolder:
	case <-time.After(patience):
		close(gated.open)
		t.Fatal("a sync waits for a mirror that replays the log")
	}
	if got := f.position(); !got.GetNotSynced() {
		t.Errorf("as the mirror replays, the position is %v, want it not synced", got)
	}

	close(gated.open)
	eventually(t, "the mirror counts for syncs once it replayed", func() bool { return !f.position().GetNotSynced() })
}

// hungMirror is a mirror's MirrorService that takes each of the owner's
// streams, as one whose copy has applied nothing, and acknowledges each
// request's last call while it isn't hung: once hang is closed, until unhang
// is, it acknowledges nothing, as a node whose disk hangs, its connection
// alive. It records the last call it was sent, and the last it
// acknowledged.
type hungMirror struct {
	pbconnect.UnimplementedMirrorServiceHandler
	hang, unhang chan struct{}
	hellos       atomic.Int32 // the streams it has taken
	sent, acked  atomic.Uint64
}

func (h *hungMirror) Apply(ctx context.Context, stream pbconnect.MirrorServiceApplyServerStream) error {
	if _, err := stream.Receive(); err != nil {
		return err
	}
	h.hellos.Add(1)
	if err := stream.Send(&pb.MirrorServiceApplyResponse{}); err != nil {
		return err
	}
	for {
		req, err := stream.Receive()
		if err != nil {
			return nil
		}
		ops := req.GetOps()
		if len(ops) == 0 {
			continue
		}
		h.sent.Store(ops[len(ops)-1].GetSeq())
		select {
		case <-h.hang:
			select {
			case <-h.unhang:
			case <-ctx.Done():
				return ctx.Err()
			}
		default:
		}
		if err := stream.Send(&pb.MirrorServiceApplyResponse{Applied: ops[len(ops)-1].GetSeq()}); err != nil {
			return err
		}
		h.acked.Store(ops[len(ops)-1].GetSeq())
	}
}

// TestHungMirrorStopsHoldingSyncs has a mirror stop acknowledging calls,
// its stream connected: a sync waits for it as for any slow mirror, until
// the oldest call it hasn't acknowledged has waited maxAckWait. It then
// counts as down: the sync returns, the folder reads not synced, and its
// sender connects again after retryPause, as after any drop.
func TestHungMirrorStopsHoldingSyncs(t *testing.T) {
	c := newTestCluster(t)
	owner, mirror := c.node(t), c.node(t)
	hung := &hungMirror{hang: make(chan struct{}), unhang: make(chan struct{})}
	port := c.serveServices(t, "127.0.0.1:0", mirror, func(rpc *connect.Server) { pbconnect.RegisterMirrorServiceHandler(rpc, hung) }, identityWrap)
	fake := clock.NewFake(time.Now())
	f, err := openOwned(owner, t.TempDir(), slog.New(slog.DiscardHandler), &pb.StorageClusterFolder{Generation: 1, Mirrors: []*pb.StorageMirror{{NodeId: mirror.id.String(), Address: port.addr}}}, fake)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		close(hung.unhang)
		if err := f.close(); err != nil {
			t.Error(err)
		}
	})
	eventually(t, "the mirror is live", func() bool { return !f.position().GetNotSynced() })
	fh := clusterFile(t, f)
	eventually(t, "the mirror acknowledged the calls", func() bool { return hung.acked.Load() == f.log.last() })

	close(hung.hang)
	before := f.log.last()
	clusterFolder := make(chan struct{})
	go func() {
		defer close(clusterFolder)
		mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: fh})
	}()
	eventually(t, "the mirror was sent the sync", func() bool { return hung.sent.Load() > before })
	fake.Advance(maxAckWait - time.Second)
	select {
	case <-clusterFolder:
		t.Fatalf("a sync returned before the mirror had left it unacknowledged for %v", maxAckWait)
	case <-time.After(100 * time.Millisecond):
	}
	fake.Advance(time.Second)
	select {
	case <-clusterFolder:
	case <-time.After(patience):
		t.Fatalf("a sync still waits for a mirror that acknowledged nothing for %v", maxAckWait)
	}
	if got := f.position(); !got.GetNotSynced() {
		t.Errorf("with its one mirror hung, the position is %v, want it not synced", got)
	}
	for began := time.Now(); hung.hellos.Load() < 2; time.Sleep(10 * time.Millisecond) {
		if time.Since(began) > patience {
			t.Fatal("the hung mirror's sender didn't connect again")
		}
		fake.Advance(retryPause)
	}
}

// breakLog makes the log in logDir unable to start a segment: its folder
// is moved, and a file takes its name. It returns what puts the folder
// back.
func breakLog(t *testing.T, logDir string) (repair func()) {
	t.Helper()
	if err := os.Rename(logDir, logDir+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := errors.Join(os.Remove(logDir), os.Rename(logDir+".moved", logDir)); err != nil {
			t.Fatal(err)
		}
	}
}

// A WRITE larger than a call carries fails alone, with EINVAL, as one too
// large for the log would otherwise break the folder: the folder has no
// problem after it, the file holds none of its data, and the next write
// works.
func TestOversizedWriteFailsAlone(t *testing.T) {
	f := mirroredTest(t, newTestCluster(t).node(t))
	fh := mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "file", Flags: writable, Mode: 0o600}).GetHandle()
	resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Data: make([]byte, maxMirrorRecordBytes)})
	if errno := syscall.Errno(resp.GetErrno()); errno != syscall.EINVAL || resp.GetWritten() != 0 {
		t.Fatalf("a WRITE of %d bytes wrote %d, %v; want none, EINVAL", maxMirrorRecordBytes, resp.GetWritten(), errno)
	}
	if err := f.problem(); err != nil {
		t.Fatalf("the folder broke: %v", err)
	}
	mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Data: []byte("data")})
	if got, err := os.ReadFile(filepath.Join(f.folder.root.Name(), "file")); err != nil || string(got) != "data" {
		t.Errorf("the file holds %d bytes, %v; want the 4 of the write after", len(got), err)
	}
}

// TestBrokenClusterFolderIsNotSynced has a call that can't be logged break
// the folder: its changing calls fail, it has a problem, and it doesn't
// read synced, though its mirror is connected.
func TestBrokenClusterFolderIsNotSynced(t *testing.T) {
	m := newMirrorTest(t, 1)
	dir := t.TempDir()
	f, _ := ownedFolder(t, m.owner, dir, slog.New(slog.DiscardHandler), mirrorOf(m))
	eventually(t, "the mirror is connected", func() bool { return !f.position().GetNotSynced() })
	breakLog(t, nodefiles.ClusterLog(dir, mirroredContainer, mirroredPath))
	fh := mustCall(t, f, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "file", Flags: writable, Mode: 0o600}).GetHandle()
	data := make([]byte, MaxCallBytes)
	var failed syscall.Errno
	for i := 0; failed == 0 && i <= mirrorSegmentBytes/MaxCallBytes; i++ {
		failed = syscall.Errno(f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: int64(i * MaxCallBytes), Data: data}).GetErrno())
	}
	if failed != 0 {
		t.Fatalf("a WRITE as the log couldn't start a segment failed with %v, want it to succeed on the copy", failed)
	}
	if errno := syscall.Errno(f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "dir", Mode: 0o755}).GetErrno()); errno != syscall.EIO {
		t.Fatalf("a MKDIR once the folder broke = %v, want EIO", errno)
	}
	if f.problem() == nil {
		t.Error("the broken folder has no problem")
	}
	if got := f.position(); !got.GetNotSynced() {
		t.Errorf("the broken folder's position is %v, want it not synced", got)
	}
}
