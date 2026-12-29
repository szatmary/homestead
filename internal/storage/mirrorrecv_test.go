package storage

import (
	"bytes"
	"context"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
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
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/transport"
)

// The Cluster folder of the mirror tests: path /data of container app.
const (
	mirroredContainer = "app"
	mirroredPath      = "/data"
)

// mirrorTest is a Cluster folder whose owner, node owner, keeps its copy in
// src, and logs each changing call it makes there, as the storage-client
// does, to stream to node mirror, whose MirrorServer keeps the other copy.
// The owner's log has the ID log and the number logNumber, begins on an
// empty copy if fromEmpty says so, and keeps its calls from first on, as
// its streams say.
type mirrorTest struct {
	cluster       *testCluster
	owner, mirror *testNode
	server        *MirrorServer
	port          *testPort
	gen           uint64
	log           uuid.UUID
	logNumber     uint64
	fromEmpty     bool
	first         uint64

	src    *folder
	srcDir string
	logged map[uint64]bool // the owner's handles whose OPEN or CREATE was logged
	ops    []*pb.MirrorOp
	claims atomic.Int64 // the claims of the mirror's folders of copies held
}

func newMirrorTest(t *testing.T, gen uint64) *mirrorTest {
	t.Helper()
	c := newTestCluster(t)
	m := &mirrorTest{cluster: c, owner: c.node(t), mirror: c.node(t), gen: gen, log: uuid.New(), logNumber: 1, fromEmpty: true, first: 1, logged: map[uint64]bool{}}
	m.src, m.srcDir = testFolder(t, 0x0a)
	m.startServer(t)
	return m
}

// startServer starts the mirror's MirrorServer, with a view that has the
// owner own the folder at m.gen, and serves it. Its claim makes the folder
// of the container's copies, and counts the claims held.
func (m *mirrorTest) startServer(t *testing.T) {
	t.Helper()
	claim := func(container string, _ time.Time) (func(), error) {
		if err := os.MkdirAll(nodefiles.ClusterFoldersDir(m.mirror.dir, container), 0o700); err != nil {
			return nil, err
		}
		m.claims.Add(1)
		var once sync.Once
		return func() { once.Do(func() { m.claims.Add(-1) }) }, nil
	}
	m.server = NewMirrorServer(MirrorConfig{
		Dir: m.mirror.dir, Self: m.mirror.id, Claim: claim,
		Nodes: m.mirror.h3Client(), AddressOf: noAddresses, Clock: clock.Real(), Log: slog.New(slog.DiscardHandler),
	})
	t.Cleanup(m.server.Close)
	m.setOwner(m.owner)
	m.port = m.cluster.serveMirror(t, m.mirror, m.server)
}

// setOwner sets the mirror's view: owner owns the folder at m.gen. It
// returns once a copy the view no longer lists is closed.
func (m *mirrorTest) setOwner(owner *testNode) {
	m.server.SetView(MirrorView{mirroredContainer: {Owner: owner.id, Generation: m.gen, Folders: []string{mirroredPath}}})
	m.server.closing.Wait()
}

// copyDir is the mirror's copy of the folder.
func (m *mirrorTest) copyDir() string {
	return nodefiles.ClusterFolder(m.mirror.dir, mirroredContainer, mirroredPath)
}

// do makes call in the owner's copy, and logs it, if it is logged, as the
// next op. It returns the response.
func (m *mirrorTest) do(t *testing.T, call *pb.FileCallRequest) *pb.FileCallResponse {
	t.Helper()
	resp := m.src.call(call)
	if c := loggedCall(call, resp, func(fh uint64) bool { return m.logged[fh] }); c != nil {
		switch c.GetOp() {
		case pb.FileOp_FILE_OP_OPEN, pb.FileOp_FILE_OP_CREATE:
			m.logged[c.GetHandle()] = true
		case pb.FileOp_FILE_OP_RELEASE:
			delete(m.logged, c.GetHandle())
		}
		m.ops = append(m.ops, &pb.MirrorOp{Generation: m.gen, Seq: uint64(len(m.ops)) + 1, Call: c})
	}
	return resp
}

// must makes call as do does, and fails the test unless it succeeds.
func (m *mirrorTest) must(t *testing.T, call *pb.FileCallRequest) *pb.FileCallResponse {
	t.Helper()
	resp := m.do(t, call)
	if resp.GetErrno() != 0 {
		t.Fatalf("%v %s in the owner's copy: %v", call.GetOp(), call.GetPath(), syscall.Errno(resp.GetErrno()))
	}
	return resp
}

// mirrorStream is an Apply stream from a node to the mirror.
type mirrorStream struct {
	stream pbconnect.MirrorServiceApplyClientStream
	cancel context.CancelFunc
}

// open opens an Apply stream from node from, of the log m names, and
// returns it, with the copy's applied sequence, the first answer, or the
// stream's error.
func (m *mirrorTest) open(t *testing.T, from *testNode, container, folder string) (*mirrorStream, uint64, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(transport.WithPeer(context.Background(), m.mirror.id))
	t.Cleanup(cancel)
	stream, err := newMirrorClient(from.h3Client(), "https://"+m.port.addr).Apply(ctx)
	if err != nil {
		cancel()
		return nil, 0, err
	}
	s := &mirrorStream{stream: stream, cancel: cancel}
	t.Cleanup(func() { _ = stream.Close() })
	hello := &pb.MirrorServiceApplyRequest{Container: container, Folder: folder, Generation: m.gen, LogId: m.log[:], LogNumber: m.logNumber, FromEmpty: m.fromEmpty, First: m.first}
	if err := stream.Send(hello); err != nil {
		return nil, 0, s.err(err)
	}
	resp, err := stream.Receive()
	if err != nil {
		return nil, 0, err
	}
	return s, resp.GetApplied(), nil
}

// err is the stream's own error, once a send fails for it.
func (s *mirrorStream) err(sendErr error) error {
	if _, err := s.stream.Receive(); err != nil {
		return err
	}
	return sendErr
}

// send sends ops, and returns the copy's applied sequence once it is last,
// the sequence of the last of them, or the stream's error.
func (s *mirrorStream) send(ops []*pb.MirrorOp) (uint64, error) {
	if err := s.stream.Send(&pb.MirrorServiceApplyRequest{Container: mirroredContainer, Folder: mirroredPath, Ops: ops}); err != nil {
		return 0, s.err(err)
	}
	last := ops[len(ops)-1].GetSeq()
	for {
		resp, err := s.stream.Receive()
		if err != nil {
			return 0, err
		}
		if resp.GetApplied() >= last {
			return resp.GetApplied(), nil
		}
	}
}

// openOwner opens an Apply stream from the owner, and fails the test unless
// the copy has applied want.
func (m *mirrorTest) openOwner(t *testing.T, want uint64) *mirrorStream {
	t.Helper()
	s, applied, err := m.open(t, m.owner, mirroredContainer, mirroredPath)
	if err != nil {
		t.Fatal(err)
	}
	if applied != want {
		t.Fatalf("the copy has applied %d, want %d", applied, want)
	}
	return s
}

// sendAll sends the ops logged from seq on, and fails the test unless the
// copy applies them all.
func (m *mirrorTest) sendAll(t *testing.T, s *mirrorStream, seq uint64) {
	t.Helper()
	applied, err := s.send(m.ops[seq-1:])
	if err != nil {
		t.Fatal(err)
	}
	if want := uint64(len(m.ops)); applied != want {
		t.Fatalf("the copy has applied %d, want %d", applied, want)
	}
}

// fileState is what the mirror tests compare of a file: its type and mode,
// what it holds or links to, and which other names it is linked under.
type fileState struct {
	mode    fs.FileMode
	content string
	links   uint64
}

// treeOf returns the state of each file under dir, by path.
func treeOf(t *testing.T, dir string) map[string]fileState {
	t.Helper()
	tree := map[string]fileState{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		st := fileState{mode: info.Mode(), links: uint64(info.Sys().(*syscall.Stat_t).Nlink)}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			st.content, err = os.Readlink(p)
		case info.Mode().IsRegular():
			var b []byte
			b, err = os.ReadFile(p)
			st.content = string(b)
		case info.IsDir():
			st.links = 0 // a folder's count is the file system's own
		}
		tree[rel] = st
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func wantSameTree(t *testing.T, want, got string) {
	t.Helper()
	a, b := treeOf(t, want), treeOf(t, got)
	for p, st := range a {
		if b[p] != st {
			t.Errorf("%s: the copy has %+v, want %+v", p, b[p], st)
		}
	}
	for p := range b {
		if _, ok := a[p]; !ok {
			t.Errorf("%s: in the copy only", p)
		}
	}
}

func TestMirrorCopyMatchesAfterEveryChangingCall(t *testing.T) {
	m := newMirrorTest(t, 1)
	s := m.openOwner(t, 0)
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "dir", Mode: 0o750})
	fh := m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "dir/a", Flags: writable, Mode: 0o640}).GetHandle()
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: 0, Data: []byte("hello, world")})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: 20, Data: []byte("past a hole")})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: fh})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_SETATTR, Handle: fh, Setattr: &pb.FileSetattr{Size: proto.Uint64(25)}})
	// A read is never logged.
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_READ, Handle: fh, Size: 5})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: fh})
	m.sendAll(t, s, 1)
	wantSameTree(t, m.srcDir, m.copyDir())

	next := uint64(len(m.ops)) + 1
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_SETATTR, Path: "dir/a", Setattr: &pb.FileSetattr{Mode: proto.Uint32(0o604)}})
	ro := m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: "dir/a", Flags: &pb.FileOpenFlags{}}).GetHandle()
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: ro})
	tr := m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: "dir/a", Flags: &pb.FileOpenFlags{Write: true, Truncate: true}}).GetHandle()
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: tr, Data: []byte("new")})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: tr})
	ap := m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: "dir/a", Flags: &pb.FileOpenFlags{Write: true, Append: true}}).GetHandle()
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: ap, Data: []byte(" and more")})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: ap})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LINK, Path: "dir/a", NewPath: "b"})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_SYMLINK, Target: "dir/a", Path: "c"})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "gone", Mode: 0o700})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_REMOVE, Path: "gone"})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RENAME, Path: "dir", NewPath: "moved"})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNCDIR, Path: "moved"})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_SETATTR, Path: "b", Setattr: &pb.FileSetattr{Mode: proto.Uint32(0o600)}})
	// A rename over a file that is there, and over a name of a file linked
	// under another: the link count of moved/a drops as b goes.
	over := m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "new", Flags: writable, Mode: 0o600}).GetHandle()
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: over, Data: []byte("replaces")})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: over})
	old := m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "old", Flags: writable, Mode: 0o644}).GetHandle()
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: old})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RENAME, Path: "new", NewPath: "old"})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RENAME, Path: "old", NewPath: "b"})
	// A call that fails is never logged.
	if resp := m.do(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "moved", Mode: 0o700}); resp.GetErrno() != uint32(syscall.EEXIST) {
		t.Fatalf("MKDIR of a folder that is there: %v", syscall.Errno(resp.GetErrno()))
	}
	for _, op := range m.ops[next-1:] {
		if op.GetCall().GetHandle() == ro {
			t.Fatalf("a read-only open was logged: %v", op.GetCall())
		}
	}
	m.sendAll(t, s, next)
	wantSameTree(t, m.srcDir, m.copyDir())
}

func TestMirrorWritesAnUnlinkedOpenFile(t *testing.T) {
	m := newMirrorTest(t, 1)
	s := m.openOwner(t, 0)
	fh := m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "scratch", Flags: writable, Mode: 0o600}).GetHandle()
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_REMOVE, Path: "scratch"})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Data: []byte("unlinked, still open")})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_SETATTR, Handle: fh, Setattr: &pb.FileSetattr{Size: proto.Uint64(8)}})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: fh})
	m.sendAll(t, s, 1)
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: fh})
	m.sendAll(t, s, uint64(len(m.ops)))
	wantSameTree(t, m.srcDir, m.copyDir())
}

func TestReceiverResumesAfterItsAppliedSequence(t *testing.T) {
	m := newMirrorTest(t, 1)
	s := m.openOwner(t, 0)
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "one", Mode: 0o755})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "two", Mode: 0o755})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNCDIR, Path: "."})
	m.sendAll(t, s, 1)
	s.cancel()

	// A second stream sends from before the copy's position: the calls it
	// has are skipped, as a MKDIR applied twice would fail.
	s = m.openOwner(t, 3)
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "three", Mode: 0o755})
	m.sendAll(t, s, 2)
	wantSameTree(t, m.srcDir, m.copyDir())
	s.cancel()

	// So does a server started again, by the position it saved.
	m.server.Close()
	m.port.stop()
	m.startServer(t)
	s = m.openOwner(t, 4)
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "four", Mode: 0o755})
	m.sendAll(t, s, 1)
	wantSameTree(t, m.srcDir, m.copyDir())

	// A call past the next is refused.
	gap := &pb.MirrorOp{Generation: 1, Seq: uint64(len(m.ops)) + 2, Call: &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "six", Mode: 0o755}}
	_, err := s.send([]*pb.MirrorOp{gap})
	wantCode(t, "a call past the next", err, connect.CodeFailedPrecondition)
}

// A stream of a log that no longer keeps the call after the copy's
// position is refused: the copy catches up by comparison.
func TestReceiverRefusesALogThatLacksItsNextCall(t *testing.T) {
	m := newMirrorTest(t, 1)
	s := m.openOwner(t, 0)
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "one", Mode: 0o755})
	m.sendAll(t, s, 1)
	s.cancel()
	m.first = 3
	_, _, err := m.open(t, m.owner, mirroredContainer, mirroredPath)
	wantCode(t, "a stream of a log from call 3 to a copy at call 1", err, connect.CodeFailedPrecondition)
	m.first = 2
	m.openOwner(t, 1)
}

func TestReceiverRefusesAnOldGeneration(t *testing.T) {
	m := newMirrorTest(t, 2)
	s := m.openOwner(t, 0)
	old := &pb.MirrorOp{Generation: 1, Seq: 1, Call: &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "old", Mode: 0o755}}
	_, err := s.send([]*pb.MirrorOp{old})
	wantCode(t, "a call of generation 1 to a copy of generation 2", err, connect.CodeFailedPrecondition)
	if _, err := os.Lstat(filepath.Join(m.copyDir(), "old")); !os.IsNotExist(err) {
		t.Fatalf("the old generation's call was applied: %v", err)
	}
}

// TestReceiverRefusesAnyoneButTheOwner refuses a stream from another node,
// of a folder the copy doesn't keep, or that sends no changing call.
func TestReceiverRefusesAnyoneButTheOwner(t *testing.T) {
	m := newMirrorTest(t, 1)
	other := m.cluster.node(t)
	_, _, err := m.open(t, other, mirroredContainer, mirroredPath)
	wantCode(t, "a stream from a node that doesn't own the folder", err, connect.CodePermissionDenied)
	_, _, err = m.open(t, m.owner, mirroredContainer, "/elsewhere")
	wantCode(t, "a stream of a folder the node keeps no copy of", err, connect.CodeNotFound)
	_, _, err = m.open(t, m.owner, "web", mirroredPath)
	wantCode(t, "a stream of a container the node keeps no copy of", err, connect.CodeNotFound)

	s := m.openOwner(t, 0)
	read := &pb.MirrorOp{Generation: 1, Seq: 1, Call: &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_READ, Handle: 1, Size: 4}}
	_, err = s.send([]*pb.MirrorOp{read})
	wantCode(t, "a stream that sends a READ", err, connect.CodeInvalidArgument)
}

// TestReceiverRefusesACopyThatDiffers marks the copy as differing once a
// call fails on it, and refuses every stream after, until it is caught up.
func TestReceiverRefusesACopyThatDiffers(t *testing.T) {
	m := newMirrorTest(t, 1)
	s := m.openOwner(t, 0)
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "dir", Mode: 0o755})
	if err := os.MkdirAll(filepath.Join(m.copyDir(), "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := s.send(m.ops)
	wantCode(t, "a MKDIR of a folder the copy has already", err, connect.CodeFailedPrecondition)
	_, _, err = m.open(t, m.owner, mirroredContainer, mirroredPath)
	wantCode(t, "a stream to a copy that differs", err, connect.CodeFailedPrecondition)

	m.server.Close()
	m.port.stop()
	m.startServer(t)
	_, _, err = m.open(t, m.owner, mirroredContainer, mirroredPath)
	wantCode(t, "a stream to a copy that differs, after a restart", err, connect.CodeFailedPrecondition)
	if !bytes.Contains([]byte(err.Error()), []byte("differs")) {
		t.Fatalf("the refusal %q doesn't say the copy differs", err)
	}
}

// positionPath is the file of the position of node dir's copy of the
// folder.
func positionPath(dir string) string {
	return filepath.Join(nodefiles.ClusterLog(dir, mirroredContainer, mirroredPath), copyPositionFile)
}

// snapshot keeps what the file at path holds now, and returns what writes
// it back, as a crash would leave the file on the disk as of now.
func snapshot(t *testing.T, path string) (restore func()) {
	t.Helper()
	kept, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.WriteFile(path, kept, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// wantDiffers fails the test unless err is the refusal of a copy that
// differs.
func wantDiffers(t *testing.T, what string, err error) {
	t.Helper()
	wantCode(t, what, err, connect.CodeFailedPrecondition)
	if !strings.Contains(err.Error(), "differs") {
		t.Fatalf("%s = %v, which doesn't say the copy differs", what, err)
	}
}

// wantPosition fails the test unless the mirror reports want alone.
func (m *mirrorTest) wantPosition(t *testing.T, want CopyPosition) {
	t.Helper()
	want.Container, want.Folder = mirroredContainer, mirroredPath
	if got := m.server.Positions(); len(got) != 1 || got[0] != want {
		t.Fatalf("the mirror's positions are %+v, want %+v alone", got, want)
	}
}

// TestOldOwnerRefusesTheNewOwnersLog has the folder's first owner, now a
// mirror, refuse the log of the owner that took over: its copy holds its
// own calls, which the new owner may never have had.
func TestOldOwnerRefusesTheNewOwnersLog(t *testing.T) {
	m := newMirrorTest(t, 2)
	old, closeOld := ownedFolder(t, m.mirror, m.mirror.dir, slog.New(slog.DiscardHandler))
	clusterFile(t, old)
	if err := closeOld(); err != nil {
		t.Fatal(err)
	}
	before := treeOf(t, m.copyDir())
	_, _, err := m.open(t, m.owner, mirroredContainer, mirroredPath)
	wantDiffers(t, "the new owner's stream to the old owner's copy", err)
	m.wantPosition(t, CopyPosition{Owner: m.mirror.id, Generation: 1, LogNumber: 1, Applied: 2, Differs: true})
	if after := treeOf(t, m.copyDir()); !maps.Equal(after, before) {
		t.Fatalf("the refused copy changed: %v, from %v", after, before)
	}
}

// TestCopyThatHoldsNoCallTakesOnlyAnEmptyLog refuses a log onto a copy that
// holds no call but isn't empty, and a log that didn't begin on an empty
// copy onto one that is, as a node added to the list after a move has.
func TestCopyThatHoldsNoCallTakesOnlyAnEmptyLog(t *testing.T) {
	t.Run("a copy that isn't empty", func(t *testing.T) {
		m := newMirrorTest(t, 1)
		if err := os.MkdirAll(m.copyDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(m.copyDir(), "left"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _, err := m.open(t, m.owner, mirroredContainer, mirroredPath)
		wantDiffers(t, "a stream to a copy with a file and no position", err)
		m.wantPosition(t, CopyPosition{Differs: true})
	})
	t.Run("a log that didn't begin empty", func(t *testing.T) {
		m := newMirrorTest(t, 2)
		m.fromEmpty = false
		_, _, err := m.open(t, m.owner, mirroredContainer, mirroredPath)
		wantDiffers(t, "a log that didn't begin empty, to an empty copy", err)
		m.wantPosition(t, CopyPosition{Differs: true})
	})
}

// TestCopyThatTakesAnEmptyLogSavesItsPosition has an empty copy that takes
// a log begun on an empty copy hold that log's calls up to none, before the
// owner's first call, through a restart: it is level with the owner's, as
// placement and the page read it, and takes the owner's stream again.
func TestCopyThatTakesAnEmptyLogSavesItsPosition(t *testing.T) {
	m := newMirrorTest(t, 1)
	s := m.openOwner(t, 0)
	want := CopyPosition{Owner: m.owner.id, Generation: 1, LogNumber: 1}
	m.wantPosition(t, want)
	s.cancel()
	m.server.Close()
	m.port.stop()

	m.startServer(t)
	m.wantPosition(t, want)
	m.openOwner(t, 0)
}

// TestMirrorCopyFoundDirtyDiffers restarts a mirror as a crash past its
// last sync would leave its position: dirty. The copy then differs, and
// the owner's calls since that sync aren't applied again: not the rename
// over db, nor the append.
func TestMirrorCopyFoundDirtyDiffers(t *testing.T) {
	m := newMirrorTest(t, 1)
	s := m.openOwner(t, 0)
	write := func(path string, flags *pb.FileOpenFlags, data string) {
		fh := m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: path, Flags: flags, Mode: 0o600}).GetHandle()
		m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Data: []byte(data)})
		m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: fh})
	}
	write("db", writable, "one")
	write("journal", writable, "one;")
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNCDIR, Path: "."})
	write("tmp", writable, "two")
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RENAME, Path: "tmp", NewPath: "db"})
	write("journal", &pb.FileOpenFlags{Write: true, Append: true}, "two;")
	m.sendAll(t, s, 1)
	crashed := snapshot(t, positionPath(m.mirror.dir))
	s.cancel()
	m.server.Close()
	m.port.stop()
	crashed()

	m.startServer(t)
	_, _, err := m.open(t, m.owner, mirroredContainer, mirroredPath)
	wantDiffers(t, "a stream to a copy found dirty", err)
	m.wantPosition(t, CopyPosition{Owner: m.owner.id, Generation: 1, LogNumber: 1, Applied: 7, Differs: true})
	wantSameTree(t, m.srcDir, m.copyDir())
}

// TestReceiverRefusesASecondOwnerAtTheSameGeneration has the mirror refuse
// the log of a node that owns the folder at the generation whose calls of
// another owner the copy holds, as two leaders could each have written.
func TestReceiverRefusesASecondOwnerAtTheSameGeneration(t *testing.T) {
	m := newMirrorTest(t, 2)
	s := m.openOwner(t, 0)
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "first", Mode: 0o755})
	m.sendAll(t, s, 1)
	s.cancel()

	second := m.cluster.node(t)
	m.setOwner(second)
	m.log = uuid.New()
	_, _, err := m.open(t, second, mirroredContainer, mirroredPath)
	wantDiffers(t, "a second owner's stream at the same generation", err)
	m.wantPosition(t, CopyPosition{Owner: m.owner.id, Generation: 2, LogNumber: 1, Applied: 1, Differs: true})
}

// TestReceiverRefusesItsLogUnderAnotherNumber refuses a stream that names
// the log the copy holds by its ID, but under another number, which no owner
// sends: the copy differs. A stream that names no number is refused too.
func TestReceiverRefusesItsLogUnderAnotherNumber(t *testing.T) {
	m := newMirrorTest(t, 1)
	s := m.openOwner(t, 0)
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "first", Mode: 0o755})
	m.sendAll(t, s, 1)
	s.cancel()

	m.logNumber = 0
	_, _, err := m.open(t, m.owner, mirroredContainer, mirroredPath)
	wantCode(t, "a stream that names no log number", err, connect.CodeInvalidArgument)
	m.logNumber = 2
	_, _, err = m.open(t, m.owner, mirroredContainer, mirroredPath)
	wantDiffers(t, "a stream of the copy's log under another number", err)
	m.wantPosition(t, CopyPosition{Owner: m.owner.id, Generation: 1, LogNumber: 1, Applied: 1, Differs: true})
}

// TestEveryCopyReportsAPosition reports the position of each copy the view
// lists with no stream open, after a restart: as its file holds it; none
// for a copy that has none; one that differs for a copy found dirty. A copy
// the node owns, which its storage-client doesn't hold, is reported too.
func TestEveryCopyReportsAPosition(t *testing.T) {
	m := newMirrorTest(t, 1)
	s := m.openOwner(t, 0)
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "dir", Mode: 0o755})
	m.must(t, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "dir/sub", Mode: 0o755})
	m.sendAll(t, s, 1)
	dirty := snapshot(t, positionPath(m.mirror.dir))
	s.cancel()
	m.server.Close()
	m.port.stop()

	m.startServer(t)
	m.server.SetView(MirrorView{
		mirroredContainer: {Owner: m.owner.id, Generation: 1, Folders: []string{mirroredPath, "/config"}},
		"own":             {Owner: m.mirror.id, Generation: 1, Folders: []string{mirroredPath}},
	})
	want := []CopyPosition{
		{Container: mirroredContainer, Folder: "/config"},
		{Container: mirroredContainer, Folder: mirroredPath, Owner: m.owner.id, Generation: 1, LogNumber: 1, Applied: 2},
		{Container: "own", Folder: mirroredPath},
	}
	if got := m.server.Positions(); !slices.Equal(got, want) {
		t.Fatalf("the positions after a restart are %+v, want %+v", got, want)
	}
	dirty()
	want[1].Applied, want[1].Differs = 0, true
	if got := m.server.Positions(); !slices.Equal(got, want) {
		t.Fatalf("the positions with /data's found dirty are %+v, want %+v", got, want)
	}
}

// A copy holds the claim of its container's folder of copies while it is
// open, and lets go of it once it has closed, as the view drops it: its
// node may then delete the copies.
func TestCopyHoldsItsClaimWhileOpen(t *testing.T) {
	m := newMirrorTest(t, 2)
	m.openOwner(t, 0)
	if got := m.claims.Load(); got != 1 {
		t.Fatalf("with the copy open, %d claims are held, want 1", got)
	}
	m.server.SetView(MirrorView{})
	m.server.closing.Wait()
	if got := m.claims.Load(); got != 0 {
		t.Errorf("with the copy closed, %d claims are held, want none", got)
	}
}

// TestReceiverWaitsForACopyInUse refuses, for now, a stream to a copy that
// this node's storage-client has open, as this node's mount does until it
// lets go of the folder after a move: the two never change it at once. The
// copy's position, which the storage-client may be saving, isn't read
// meanwhile: the copy differs.
func TestReceiverWaitsForACopyInUse(t *testing.T) {
	m := newMirrorTest(t, 2)
	_, closeOwned := ownedFolder(t, m.mirror, m.mirror.dir, slog.New(slog.DiscardHandler))
	_, _, err := m.open(t, m.owner, mirroredContainer, mirroredPath)
	wantCode(t, "a stream to a copy this node's mount has open", err, connect.CodeUnavailable)
	m.wantPosition(t, CopyPosition{Differs: true})
	if err := closeOwned(); err != nil {
		t.Fatal(err)
	}
	_, _, err = m.open(t, m.owner, mirroredContainer, mirroredPath)
	wantDiffers(t, "a stream to the copy, once let go", err)
}
