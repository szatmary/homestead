package storage

import (
	"errors"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// moveTest is a Synced folder whose owner moves between the two nodes of
// its list, a and b. Each runs a daemon's MirrorServer, which keeps the
// node's copy for the other node and serves it, and a storage-client, which
// holds the copy while the node owns the folder.
type moveTest struct {
	a, b *moveNode
}

// moveNode is a node of a moveTest.
type moveNode struct {
	*testNode
	client *client // its storage-client
	server *MirrorServer
	port   *testPort
	calls  mirrorCalls // that its server has answered
}

func newMoveTest(t *testing.T) *moveTest {
	t.Helper()
	c := newTestCluster(t)
	m := &moveTest{}
	nodes := map[uuid.UUID]*moveNode{}
	addressOf := func(id uuid.UUID) (string, bool) {
		n, ok := nodes[id]
		if !ok {
			return "", false
		}
		return n.port.addr, true
	}
	for _, at := range []**moveNode{&m.a, &m.b} {
		n := &moveNode{testNode: c.node(t)}
		var local pbconnect.StorageClientServiceClient
		n.client, local = storageClientOf(t)
		n.server = NewMirrorServer(MirrorConfig{
			Dir: n.dir, Self: n.id,
			Claim: func(container string, _ time.Time) error {
				return os.MkdirAll(nodefiles.SyncedDir(n.dir, container), 0o700)
			},
			Local: local, H3: n.h3Client(), AddressOf: addressOf, Log: slog.New(slog.DiscardHandler),
		})
		t.Cleanup(n.server.Close)
		n.port = c.serveServices(t, "127.0.0.1:0", n.testNode, func(rpc *connect.Server) {
			pbconnect.RegisterMirrorServiceHandler(rpc, countingMirror{MirrorServer: n.server, calls: &n.calls})
		}, identityWrap)
		nodes[n.id] = n
		*at = n
	}
	return m
}

// other is the node of the list that n isn't.
func (m *moveTest) other(n *moveNode) *moveNode {
	if n == m.a {
		return m.b
	}
	return m.a
}

// view sets n's view of the folder: owner owns it at generation.
func (m *moveTest) view(n, owner *moveNode, generation uint64) {
	n.server.SetView(MirrorView{mirroredContainer: {Owner: owner.id, Generation: generation, Folders: []string{mirroredPath}, Nodes: []uuid.UUID{m.a.id, m.b.id}}})
}

// open opens n's copy, as its mount does once n owns the folder at
// generation, with the other node as its mirror, and as its previous owner
// if previous says so. n's storage-client holds the folder, which closes as
// the test ends, unless close closed it first.
func (m *moveTest) open(t *testing.T, n *moveNode, generation uint64, previous bool) (f *mirroredFolder, close func() error, err error) {
	t.Helper()
	o := m.other(n)
	mirror := &pb.StorageMirror{NodeId: o.id.String(), Address: o.port.addr}
	synced := &pb.StorageSynced{Generation: generation, Mirrors: []*pb.StorageMirror{mirror}}
	if previous {
		synced.Previous = mirror
	}
	if f, err = openOwned(n.testNode, n.dir, slog.New(slog.DiscardHandler), synced); err != nil {
		return nil, nil, err
	}
	mountSynced(n.client, f)
	close = sync.OnceValue(func() error {
		mountSynced(n.client, nil)
		return f.close()
	})
	t.Cleanup(func() {
		if err := close(); err != nil {
			t.Error(err)
		}
	})
	return f, close, nil
}

// mustOpen opens n's copy as open does, and fails the test unless it opens.
func (m *moveTest) mustOpen(t *testing.T, n *moveNode, generation uint64, previous bool) (*mirroredFolder, func() error) {
	t.Helper()
	f, close, err := m.open(t, n, generation, previous)
	if err != nil {
		t.Fatal(err)
	}
	return f, close
}

// copyDir is n's copy of the folder.
func (n *moveNode) copyDir() string {
	return nodefiles.SyncedFolder(n.dir, mirroredContainer, mirroredPath)
}

// start has a own the folder at generation 1, mirrored to b, and makes a
// file in it, which b's copy takes. It returns a's folder, the file's
// handle, still open, and what closes a's folder.
func (m *moveTest) start(t *testing.T) (*mirroredFolder, uint64, func() error) {
	t.Helper()
	m.view(m.a, m.a, 1)
	m.view(m.b, m.a, 1)
	fa, closeA := m.mustOpen(t, m.a, 1, false)
	eventually(t, "b's copy takes a's stream", func() bool { return !fa.position().GetNotSynced() })
	fh := syncedFile(t, fa)
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: fh})
	return fa, fh, closeA
}

// cutOff has b's view of the folder move on to b's ownership at generation
// 2, before a's: b's copy closes, and refuses a's calls from then on.
func (m *moveTest) cutOff() { m.view(m.b, m.b, 2) }

// letGo has a's view move on to b's ownership too, and a's storage-client
// let go of its copy, as once its container stopped.
func (m *moveTest) letGo(t *testing.T, closeA func() error) {
	t.Helper()
	m.view(m.a, m.b, 2)
	if err := closeA(); err != nil {
		t.Fatal(err)
	}
}

// A new owner takes the calls its copy lacks from the previous owner's log,
// once that node has let go of its copy, as after its container stopped
// there: the calls it logged after the new owner's copy refused its stream.
func TestNewOwnerTakesThePreviousOwnersLog(t *testing.T) {
	m := newMoveTest(t)
	fa, fh, closeA := m.start(t)
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: fh})
	m.cutOff()
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "late", Mode: 0o750})
	late := mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "late/file", Flags: writable, Mode: 0o640}).GetHandle()
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: late, Data: []byte("written as the container stopped")})
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: late})
	m.letGo(t, closeA)

	fb, _ := m.mustOpen(t, m.b, 2, true)
	wantSameTree(t, m.a.copyDir(), m.b.copyDir())
	if logs, listings := m.a.calls.logs.Load(), m.a.calls.listings.Load(); logs != 1 || listings != 0 {
		t.Errorf("b asked a for its log %d times, and its listing %d times; want its log once alone", logs, listings)
	}
	if fb.log.number != 1 || fb.log.last() != 0 {
		t.Errorf("b's log is number %d, up to call %d; want a new log, 1, with no call", fb.log.number, fb.log.last())
	}
}

// A new owner whose copy can't take the previous owner's calls, as one
// writes through a file opened before the copy's position, compares itself
// with the previous owner's copy instead.
func TestNewOwnerComparesWhereThePreviousLogFallsShort(t *testing.T) {
	m := newMoveTest(t)
	fa, fh, closeA := m.start(t)
	m.cutOff()
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: 4, Data: []byte(" and more")})
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: fh})
	m.letGo(t, closeA)

	m.mustOpen(t, m.b, 2, true)
	wantSameTree(t, m.a.copyDir(), m.b.copyDir())
	if logs, listings := m.a.calls.logs.Load(), m.a.calls.listings.Load(); logs != 1 || listings == 0 {
		t.Errorf("b asked a for its log %d times, and its listing %d times; want its log once, then its listing", logs, listings)
	}
}

// A new owner compares itself with the copy of a previous owner that
// stopped before it saved its copy clean, as after a crash: the copy may
// hold a call its log lost.
func TestNewOwnerComparesWithAPreviousOwnerThatStoppedUnclean(t *testing.T) {
	m := newMoveTest(t)
	fa, fh, closeA := m.start(t)
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: fh})
	m.cutOff()
	m.letGo(t, closeA)
	writeFile(t, filepath.Join(m.a.copyDir(), "unlogged"), []byte("made as a crashed"), 0o600)
	markDirty(t, positionPath(m.a.dir))

	m.mustOpen(t, m.b, 2, true)
	wantSameTree(t, m.a.copyDir(), m.b.copyDir())
	if logs, listings := m.a.calls.logs.Load(), m.a.calls.listings.Load(); logs != 1 || listings == 0 {
		t.Errorf("b asked a for its log %d times, and its listing %d times; want its log once, then its listing", logs, listings)
	}
}

// markDirty marks the position in the position file at path dirty, as a
// copy's process that stopped before it was synced leaves it.
func markDirty(t *testing.T, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pos, err := decodePosition(b)
	if err != nil {
		t.Fatal(err)
	}
	pos.state = copyDirty
	if err := os.WriteFile(path, encodePosition(pos), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A new owner waits while the previous owner still has its copy in use, as
// while its container stops there.
func TestNewOwnerWaitsWhileThePreviousOwnerHasItsCopy(t *testing.T) {
	m := newMoveTest(t)
	_, _, closeA := m.start(t)
	m.cutOff()
	m.view(m.a, m.b, 2)
	if _, _, err := m.open(t, m.b, 2, true); !errors.Is(err, errPreviousInUse) {
		t.Fatalf("b's open while a has its copy = %v, want %v", err, errPreviousInUse)
	}
	m.letGo(t, closeA)
	m.mustOpen(t, m.b, 2, true)
	wantSameTree(t, m.a.copyDir(), m.b.copyDir())
}

// A new owner whose previous owner can't be reached starts on its own copy:
// what that node wrote past it is lost.
func TestNewOwnerStartsAloneWithThePreviousOwnerGone(t *testing.T) {
	m := newMoveTest(t)
	fa, _, closeA := m.start(t)
	m.cutOff()
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "lost", Mode: 0o750})
	m.letGo(t, closeA)
	m.a.port.stop()

	m.mustOpen(t, m.b, 2, true)
	if _, err := os.Lstat(filepath.Join(m.b.copyDir(), "lost")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("b's copy has what a wrote after it was cut off: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(m.b.copyDir(), "file")); err != nil {
		t.Errorf("b's copy lost what it had: %v", err)
	}
}

// An owner that was cut off, and wrote on, finds the folder owned by
// another node at a newer generation as it returns: its copy catches up
// with the new owner's by comparison, which throws away what it wrote, and
// the log it kept as owner goes.
func TestReturningOwnerCatchesUpByComparison(t *testing.T) {
	m := newMoveTest(t)
	fa, _, closeA := m.start(t)
	m.cutOff()
	fb, _ := m.mustOpen(t, m.b, 2, false)
	mustCall(t, fb, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "b's", Mode: 0o750})
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "a's, cut off", Mode: 0o750})
	m.letGo(t, closeA)
	eventually(t, "a's copy caught up with b's", func() bool {
		ps := m.a.server.Positions()
		return len(ps) == 1 && ps[0].Owner == m.b.id && ps[0].Generation == 2 && !ps[0].Differs && !ps[0].CatchingUp && ps[0].Applied == fb.log.last()
	})
	eventually(t, "b streams to a's copy", func() bool { return !fb.position().GetNotSynced() })
	mustCall(t, fb, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "b's, after", Mode: 0o750})
	mustCall(t, fb, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNCDIR, Path: "."})
	wantSameTree(t, m.b.copyDir(), m.a.copyDir())
	logDir := nodefiles.SyncedLog(m.a.dir, mirroredContainer, mirroredPath)
	if _, err := os.Stat(filepath.Join(logDir, mirrorLogFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a's log as owner is still there: %v", err)
	}
}

// A planned move loses nothing: as the owner's container stops, its close
// waits for the node the copy moves to to apply each of its calls, and that
// node then starts with nothing left to take.
func TestPlannedMoveLosesNothing(t *testing.T) {
	m := newMoveTest(t)
	fa, fh, closeA := m.start(t)
	data := make([]byte, maxRead)
	r := rand.NewChaCha8([32]byte{2})
	for i := range 16 {
		_, _ = r.Read(data)
		mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: int64(i * maxRead), Data: data})
	}
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: fh})
	last := fa.log.last()
	if err := closeA(); err != nil {
		t.Fatal(err)
	}
	if got := m.b.server.Positions(); len(got) != 1 || got[0].Applied != last {
		t.Fatalf("as a's folder closed, b's copy is at %+v, want a's last call, %d", got, last)
	}

	m.view(m.a, m.b, 2)
	m.view(m.b, m.b, 2)
	m.mustOpen(t, m.b, 2, true)
	wantSameTree(t, m.a.copyDir(), m.b.copyDir())
	if logs, listings := m.a.calls.logs.Load(), m.a.calls.listings.Load(); logs != 1 || listings != 0 {
		t.Errorf("b asked a for its log %d times, and its listing %d times; want its log once alone", logs, listings)
	}
}
