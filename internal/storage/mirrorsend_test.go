package storage

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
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

// mirroredTest is the owner's Synced folder, mirrored to the nodes mirrors
// lists.
func mirroredTest(t *testing.T, owner *testNode, mirrors ...*pb.StorageMirror) *mirroredFolder {
	t.Helper()
	files, err := openFolder(t.TempDir(), &handleSource{epoch: 0x0b})
	if err != nil {
		t.Fatal(err)
	}
	l, err := openMirrorLog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := newMirroredFolder(files, l, mirroredContainer, mirroredPath, &pb.StorageSynced{Paths: []string{mirroredPath}, Generation: 1, Mirrors: mirrors},
		owner.h3Client(), context.Background(), slog.New(slog.DiscardHandler))
	t.Cleanup(func() {
		if err := f.close(); err != nil {
			t.Error(err)
		}
	})
	return f
}

// syncedFile creates a file in f and writes to it, and returns its handle.
func syncedFile(t *testing.T, f *mirroredFolder) uint64 {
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
	fh := syncedFile(t, f)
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
	fh := syncedFile(t, f)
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
	fh := syncedFile(t, f)
	if resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "dir", Mode: 0o750}); resp.GetErrno() != 0 {
		t.Fatalf("MKDIR: %v", syscall.Errno(resp.GetErrno()))
	}
	data := make([]byte, maxRead)
	for i := range mirrorSegmentBytes/maxRead + 1 {
		if resp := f.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: int64(i * maxRead), Data: data}); resp.GetErrno() != 0 {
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
