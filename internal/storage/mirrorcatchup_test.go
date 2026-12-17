package storage

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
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
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/transport"
)

// catchUpTest is a Synced folder that node owner owns: its storage-client
// mounts the copy in its data directory (ownedFolder), and its daemon's
// MirrorServer serves it to the other node of the list, node behind, which
// keeps a copy in copyDir that catches up from it.
type catchUpTest struct {
	cluster       *testCluster
	owner, behind *testNode
	folder        *mirroredFolder // the owner's
	server        *MirrorServer   // the owner's
	port          *testPort
	calls         mirrorCalls // that the owner's server has answered
	copyDir       string
	copy          *os.Root // copyDir
}

func newCatchUpTest(t *testing.T) *catchUpTest {
	t.Helper()
	c := newTestCluster(t)
	m := &catchUpTest{cluster: c, owner: c.node(t), behind: c.node(t)}
	m.folder, _ = ownedFolder(t, m.owner, m.owner.dir, slog.New(slog.DiscardHandler))
	m.server = m.ownerServer(t, m.folder)
	m.port = c.serveServices(t, "127.0.0.1:0", m.owner, func(rpc *connect.Server) {
		pbconnect.RegisterMirrorServiceHandler(rpc, countingMirror{MirrorServer: m.server, calls: &m.calls})
	}, identityWrap)
	m.copyDir = t.TempDir()
	root, err := os.OpenRoot(m.copyDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	m.copy = root
	return m
}

// ownerServer is the owner's MirrorServer, as its daemon runs it: the
// owner owns the folder at generation 1, and holds f's changing calls
// through its storage-client.
func (m *catchUpTest) ownerServer(t *testing.T, f *mirroredFolder) *MirrorServer {
	t.Helper()
	s := NewMirrorServer(MirrorConfig{
		Dir: m.owner.dir, Self: m.owner.id, Claim: func(string, time.Time) error { return nil },
		Local: holdingClient(t, f), H3: m.owner.h3Client(), AddressOf: noAddresses, Clock: clock.Real(), Log: slog.New(slog.DiscardHandler),
	})
	t.Cleanup(s.Close)
	s.SetView(MirrorView{mirroredContainer: {Owner: m.owner.id, Generation: 1, Folders: []string{mirroredPath}, Nodes: []uuid.UUID{m.owner.id, m.behind.id}}})
	return s
}

// noAddresses knows no node's address.
func noAddresses(uuid.UUID) (string, bool) { return "", false }

// holdingClient is a client of a storage-client whose one mount is of f,
// the Synced folder at mirroredPath of mirroredContainer, as the daemon's
// MirrorServer calls it to hold f's changing calls.
func holdingClient(t *testing.T, f *mirroredFolder) pbconnect.StorageClientServiceClient {
	t.Helper()
	c, client := storageClientOf(t)
	mountSynced(c, f)
	return client
}

// storageClientOf returns a storage-client that mounts nothing, and a
// client of it, as the daemon's MirrorServer calls it.
func storageClientOf(t *testing.T) (*client, pbconnect.StorageClientServiceClient) {
	t.Helper()
	return storageClientAt(t, t.TempDir(), nil)
}

// storageClientAt returns the storage-client of the node whose data
// directory is dir, which calls other nodes through h3, or through none if
// it is nil, and a client of it, as the daemon's MirrorServer calls it.
func storageClientAt(t *testing.T, dir string, h3 *http.Client) (*client, pbconnect.StorageClientServiceClient) {
	t.Helper()
	c := newClient(dir, testRunDir(dir), failingDialer{}, clock.Real(), slog.New(slog.DiscardHandler))
	if h3 != nil {
		c.h3 = h3
	}
	t.Cleanup(c.endCalls)
	rpc := connect.NewServer()
	pbconnect.RegisterStorageClientServiceHandler(rpc, c)
	return c, pbconnect.NewStorageClientServiceClient(connect.NewClient(connectinprocess.New(rpc)))
}

// mountSynced gives c a mount of mirroredContainer whose one folder is f,
// the Synced folder at mirroredPath; nil for none.
func mountSynced(c *client, f *mirroredFolder) {
	m := c.newMount(wantedMount{container: mirroredContainer})
	if f != nil {
		m.synced[mirroredPath] = f
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mounts[mirroredContainer] = m
}

// mirrorCalls counts the calls of the kinds a test watches that a
// MirrorServer answers, and holds what a test does as one comes.
type mirrorCalls struct {
	reads, listings, logs atomic.Int64
	// onRead, if set, is called with each Read before it is answered: an
	// error it returns is the answer.
	onRead atomic.Pointer[func(context.Context, *pb.MirrorServiceReadRequest) error]
	// onHold, if set, answers each Hold in the server's place.
	onHold atomic.Pointer[func(pbconnect.MirrorServiceHoldServerStream) error]
	// onListing, if set, answers each Listing in the server's place.
	onListing atomic.Pointer[func(pbconnect.MirrorServiceListingServerStream) error]
	// onBlocks, if set, is called with each Blocks before it is answered:
	// an error it returns is the answer.
	onBlocks atomic.Pointer[func(*pb.MirrorServiceBlocksRequest) error]
}

// setOnRead sets onRead; nil for none.
func (c *mirrorCalls) setOnRead(f func(context.Context, *pb.MirrorServiceReadRequest) error) {
	if f == nil {
		c.onRead.Store(nil)
		return
	}
	c.onRead.Store(&f)
}

// countingMirror is a MirrorServer that counts the calls it answers.
type countingMirror struct {
	*MirrorServer
	calls *mirrorCalls
}

func (c countingMirror) Read(ctx context.Context, req *pb.MirrorServiceReadRequest) (*pb.MirrorServiceReadResponse, error) {
	c.calls.reads.Add(1)
	if f := c.calls.onRead.Load(); f != nil {
		if err := (*f)(ctx, req); err != nil {
			return nil, err
		}
	}
	return c.MirrorServer.Read(ctx, req)
}

func (c countingMirror) Blocks(ctx context.Context, req *pb.MirrorServiceBlocksRequest, stream pbconnect.MirrorServiceBlocksServerStream) error {
	if f := c.calls.onBlocks.Load(); f != nil {
		if err := (*f)(req); err != nil {
			return err
		}
	}
	return c.MirrorServer.Blocks(ctx, req, stream)
}

func (c countingMirror) Hold(ctx context.Context, req *pb.MirrorServiceHoldRequest, stream pbconnect.MirrorServiceHoldServerStream) error {
	if f := c.calls.onHold.Load(); f != nil {
		return (*f)(stream)
	}
	return c.MirrorServer.Hold(ctx, req, stream)
}

func (c countingMirror) Listing(ctx context.Context, req *pb.MirrorServiceListingRequest, stream pbconnect.MirrorServiceListingServerStream) error {
	c.calls.listings.Add(1)
	if f := c.calls.onListing.Load(); f != nil {
		return (*f)(stream)
	}
	return c.MirrorServer.Listing(ctx, req, stream)
}

func (c countingMirror) Log(ctx context.Context, req *pb.MirrorServiceLogRequest, stream pbconnect.MirrorServiceLogServerStream) error {
	c.calls.logs.Add(1)
	return c.MirrorServer.Log(ctx, req, stream)
}

// from is node behind's client of the owner's MirrorService, and the
// context its calls go with.
func (m *catchUpTest) from(t *testing.T) (pbconnect.MirrorServiceClient, context.Context) {
	return newMirrorClient(m.behind.h3Client(), "https://"+m.port.addr), transport.WithPeer(t.Context(), m.owner.id)
}

// ownerDir is the owner's copy.
func (m *catchUpTest) ownerDir() string { return m.folder.folder.root.Name() }

// comparison is node behind's comparison of its copy with the owner's,
// through from, at generation 1, the owner's.
func (m *catchUpTest) comparison(ctx context.Context, from pbconnect.MirrorServiceClient) *comparison {
	return &comparison{ctx: ctx, from: from, key: mirrorKey{container: mirroredContainer, folder: mirroredPath}, generation: 1, root: m.copy,
		clock: clock.Real(), log: slog.New(slog.DiscardHandler), begin: func() error { return nil }}
}

// catchUp catches node behind's copy up, and fails the test unless it
// works: it returns where the copy is then.
func (m *catchUpTest) catchUp(t *testing.T) *pb.MirrorHold {
	t.Helper()
	from, ctx := m.from(t)
	held, _, err := m.comparison(ctx, from).catchUp()
	if err != nil {
		t.Fatal(err)
	}
	return held
}

func writeFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}

// A file of 5 MiB that differs in one block from the owner's takes that
// block alone; a second catch-up, with nothing changed, reads nothing, as
// the copy's file has the owner's time.
func TestCatchUpCopiesOnlyDifferingBlocks(t *testing.T) {
	m := newCatchUpTest(t)
	data := make([]byte, 5<<20)
	r := rand.NewChaCha8([32]byte{1})
	_, _ = r.Read(data)
	writeFile(t, filepath.Join(m.ownerDir(), "db"), data, 0o640)
	changed := bytes.Clone(data)
	changed[2<<20+100] ^= 0xff
	writeFile(t, filepath.Join(m.copyDir, "db"), changed, 0o600)
	held := m.catchUp(t)
	if got := m.calls.reads.Load(); got != 1 {
		t.Fatalf("the catch-up read %d blocks, want 1", got)
	}
	wantSameTree(t, m.ownerDir(), m.copyDir)
	if held.GetOwnerId() != m.owner.id.String() || held.GetGeneration() != 1 || held.GetSeq() != m.folder.log.last() ||
		!bytes.Equal(held.GetLogId(), m.folder.log.id[:]) || held.GetLogNumber() != 1 {
		t.Errorf("the copy caught up to %v, want the owner's log at its last call, %d", held, m.folder.log.last())
	}
	m.catchUp(t)
	if got := m.calls.reads.Load(); got != 1 {
		t.Errorf("a second catch-up read %d blocks more, want none", got-1)
	}
}

// What the owner's copy no longer has goes from the other: a file, a tree
// with a folder in it that can't be written, a folder where the owner has
// a file, and a file linked under a name the owner's isn't. What it has, a
// symbolic link, a file under two names and modes, a folder's setgid among
// them, comes.
func TestCatchUpRemovesWhatTheOwnerNoLongerHas(t *testing.T) {
	m := newCatchUpTest(t)
	own := m.ownerDir()
	writeFile(t, filepath.Join(own, "kept/a"), []byte("a"), 0o604)
	writeFile(t, filepath.Join(own, "was-a-folder"), []byte("now a file"), 0o600)
	writeFile(t, filepath.Join(own, "linked"), []byte("one file"), 0o600)
	if err := os.Link(filepath.Join(own, "linked"), filepath.Join(own, "kept/also")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("kept/a", filepath.Join(own, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(own, "kept"), os.ModeSetgid|0o750); err != nil {
		t.Fatal(err)
	}

	copied := m.copyDir
	writeFile(t, filepath.Join(copied, "gone"), []byte("gone"), 0o600)
	writeFile(t, filepath.Join(copied, "tree/locked/file"), []byte("deep"), 0o400)
	if err := os.Chmod(filepath.Join(copied, "tree/locked"), 0o500); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(copied, "was-a-folder/inside"), []byte("x"), 0o600)
	writeFile(t, filepath.Join(copied, "kept/a"), []byte("a"), 0o604)
	if err := os.Link(filepath.Join(copied, "kept/a"), filepath.Join(copied, "linked")); err != nil {
		t.Fatal(err)
	}
	// The copy's folder differs from the owner's by its setgid alone.
	if err := os.Chmod(filepath.Join(copied, "kept"), 0o750); err != nil {
		t.Fatal(err)
	}
	m.catchUp(t)
	wantSameTree(t, own, copied)
}

// holdOwner opens a Hold of the owner's copy from node behind, and returns
// what it holds, and what lets it go.
func (m *catchUpTest) holdOwner(t *testing.T) (*pb.MirrorHold, context.CancelFunc) {
	t.Helper()
	from, ctx := m.from(t)
	ctx, cancel := context.WithCancel(ctx)
	stream, err := from.Hold(ctx, &pb.MirrorServiceHoldRequest{Container: mirroredContainer, Folder: mirroredPath, Generation: 1})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	resp, err := stream.Receive()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	return resp.GetHeld(), cancel
}

// A Hold holds the owner's changing calls: a write waits, and goes on as
// the Hold is let go, or after 2 s. It holds the log's last call, and the
// file the container has open to write.
func TestFinalPassHoldsChangingCallsBriefly(t *testing.T) {
	m := newCatchUpTest(t)
	fh := syncedFile(t, m.folder)
	info, err := os.Stat(filepath.Join(m.ownerDir(), "file"))
	if err != nil {
		t.Fatal(err)
	}
	held, release := m.holdOwner(t)
	defer release()
	want := []*pb.MirrorHandle{{Handle: fh, Ino: info.Sys().(*syscall.Stat_t).Ino}}
	if held.GetSeq() != 2 || len(held.GetHandles()) != 1 || held.GetHandles()[0].GetHandle() != want[0].GetHandle() || held.GetHandles()[0].GetIno() != want[0].GetIno() {
		t.Fatalf("the hold holds %v, want call 2, and the file open as %v", held, want)
	}
	write := func() <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			if resp := m.folder.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Data: []byte("more")}); resp.GetErrno() != 0 {
				t.Errorf("WRITE: %v", syscall.Errno(resp.GetErrno()))
			}
		}()
		return done
	}
	wrote := write()
	select {
	case <-wrote:
		t.Fatal("a write went on during the hold")
	case <-time.After(300 * time.Millisecond):
	}
	release()
	select {
	case <-wrote:
	case <-time.After(time.Second):
		t.Fatal("a write held still waits a second after the hold was let go")
	}

	_, release = m.holdOwner(t)
	defer release()
	began := time.Now()
	select {
	case <-write():
	case <-time.After(maxHold + time.Second):
		t.Fatalf("a write during a hold not let go still waits after %v", maxHold+time.Second)
	}
	if took := time.Since(began); took < maxHold-200*time.Millisecond {
		t.Fatalf("a write during a hold not let go took %v, want about %v", took, maxHold)
	}
}

// slowFirstListing is a client of a MirrorService whose listing, as the
// final pass first asks for it, comes only after the owner's hold has run
// out, and a write held meanwhile has gone on.
type slowFirstListing struct {
	pbconnect.MirrorServiceClient
	holds    atomic.Int32
	listings atomic.Int32
	write    func() <-chan struct{}
}

func (s *slowFirstListing) Hold(ctx context.Context, req *pb.MirrorServiceHoldRequest) (pbconnect.MirrorServiceHoldClientStream, error) {
	s.holds.Add(1)
	return s.MirrorServiceClient.Hold(ctx, req)
}

func (s *slowFirstListing) Listing(ctx context.Context, req *pb.MirrorServiceListingRequest) (pbconnect.MirrorServiceListingClientStream, error) {
	if s.holds.Load() == 1 && s.listings.Add(1) == 1 {
		<-s.write()
	}
	return s.MirrorServiceClient.Listing(ctx, req)
}

// A final pass whose hold runs out before it is done finds the owner's
// copy moved on, and is taken again.
func TestFinalPassRepeatsOnceItsHoldRunsOut(t *testing.T) {
	m := newCatchUpTest(t)
	fh := syncedFile(t, m.folder)
	from, ctx := m.from(t)
	slow := &slowFirstListing{MirrorServiceClient: from, write: func() <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			m.folder.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: 4, Data: []byte(" and more")})
		}()
		return done
	}}
	held, _, err := m.comparison(ctx, slow).catchUp()
	if err != nil {
		t.Fatal(err)
	}
	if got := slow.holds.Load(); got < 4 {
		t.Errorf("the catch-up held the owner's calls %d times, want two final passes, of two holds each", got)
	}
	if held.GetSeq() != 3 {
		t.Errorf("the copy caught up to call %d, want 3, the write the first final pass missed", held.GetSeq())
	}
	wantSameTree(t, m.ownerDir(), m.copyDir)
}

// keepCopy starts node behind's MirrorServer (behindServer), and has the
// owner's folder stream to it (stream). It returns the server, and its copy
// of the folder.
func (m *catchUpTest) keepCopy(t *testing.T) (*MirrorServer, string) {
	t.Helper()
	s := m.behindServer(t, clock.Real())
	m.stream(t, s)
	return s, nodefiles.SyncedFolder(m.behind.dir, mirroredContainer, mirroredPath)
}

// behindServer starts node behind's MirrorServer, which keeps a copy of
// the folder for the owner, and knows the owner's address, as its daemon
// runs it: after another, as after a restart. It keeps time by clk.
func (m *catchUpTest) behindServer(t *testing.T, clk clock.Clock) *MirrorServer {
	t.Helper()
	return m.behindServerVia(t, clk, m.behind.h3Client())
}

// behindServerVia is behindServer, whose server calls the owner through h3.
func (m *catchUpTest) behindServerVia(t *testing.T, clk clock.Clock, h3 *http.Client) *MirrorServer {
	t.Helper()
	s := NewMirrorServer(MirrorConfig{
		Dir: m.behind.dir, Self: m.behind.id,
		Claim: func(container string, _ time.Time) error {
			return os.MkdirAll(nodefiles.SyncedDir(m.behind.dir, container), 0o700)
		},
		H3:        h3,
		AddressOf: func(id uuid.UUID) (string, bool) { return m.port.addr, id == m.owner.id },
		Clock:     clk,
		Log:       slog.New(slog.DiscardHandler),
	})
	t.Cleanup(s.Close)
	s.SetView(MirrorView{mirroredContainer: {Owner: m.owner.id, Generation: 1, Folders: []string{mirroredPath}, Nodes: []uuid.UUID{m.owner.id, m.behind.id}}})
	return s
}

// stream serves s, node behind's MirrorServer, and has the owner's folder
// stream to it. It returns s's port.
func (m *catchUpTest) stream(t *testing.T, s *MirrorServer) *testPort {
	t.Helper()
	port := m.cluster.serveMirror(t, m.behind, s)
	m.folder.setMirrors([]*pb.StorageMirror{{NodeId: m.behind.id.String(), Address: port.addr}})
	return port
}

// A copy that differs catches up on its own as its owner streams to it,
// no longer differs, and takes the owner's calls after, through the file
// the owner's container had open to write.
func TestCopyThatDiffersCatchesUpAsItsOwnerStreams(t *testing.T) {
	m := newCatchUpTest(t)
	fh := syncedFile(t, m.folder)
	copied := nodefiles.SyncedFolder(m.behind.dir, mirroredContainer, mirroredPath)
	writeFile(t, filepath.Join(copied, "stray"), []byte("never the owner's"), 0o600)
	s, _ := m.keepCopy(t)
	eventually(t, "the copy caught up", func() bool {
		ps := s.Positions()
		return len(ps) == 1 && !ps[0].Differs && !ps[0].CatchingUp && ps[0].Applied == m.folder.log.last()
	})
	wantSameTree(t, m.ownerDir(), copied)
	eventually(t, "the owner streams to the copy again", func() bool { return !m.folder.position().GetNotSynced() })
	mustCall(t, m.folder, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: 4, Data: []byte(" and more")})
	mustCall(t, m.folder, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: fh})
	wantSameTree(t, m.ownerDir(), copied)
	if got := s.Positions(); len(got) != 1 || got[0].Differs || got[0].Applied != m.folder.log.last() {
		t.Errorf("the copy is at %+v, want the owner's last call, %d, not differing", got, m.folder.log.last())
	}
}

// A new copy, empty, whose owner's log began on an empty copy but no longer
// keeps its first call, as of a node added to the list once the log was
// trimmed, catches up by comparison, and then takes the owner's stream.
func TestNewCopyCatchesUpFromALogThatNoLongerKeepsItsFirstCall(t *testing.T) {
	m := newCatchUpTest(t)
	fh := mustCall(t, m.folder, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "file", Flags: writable, Mode: 0o600}).GetHandle()
	data := make([]byte, maxRead)
	for i := range mirrorSegmentBytes/maxRead + 1 {
		mustCall(t, m.folder, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: int64(i * maxRead), Data: data})
	}
	if err := m.folder.log.trim(m.folder.log.last()); err != nil {
		t.Fatal(err)
	}
	if !m.folder.log.fromEmpty || m.folder.log.first() == 1 {
		t.Fatalf("the owner's log began on an empty copy %v, and keeps calls from %d; want a log begun empty, trimmed", m.folder.log.fromEmpty, m.folder.log.first())
	}
	s, copied := m.keepCopy(t)
	eventually(t, "the copy caught up", func() bool { return caughtUp(s, m.folder.log.last()) })
	eventually(t, "the owner streams to the copy", func() bool { return !m.folder.position().GetNotSynced() })
	mustCall(t, m.folder, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: fh})
	wantSameTree(t, m.ownerDir(), copied)
}

// The owner's daemon serves its copy to the nodes of the list alone; it
// refuses a path that is no clean one in the folder, a file no longer
// there, and one that is no regular file.
func TestCopyIsServedToItsListAlone(t *testing.T) {
	m := newCatchUpTest(t)
	writeFile(t, filepath.Join(m.ownerDir(), "dir/file"), []byte("x"), 0o600)
	stranger := m.cluster.node(t)
	stream, err := newMirrorClient(stranger.h3Client(), "https://"+m.port.addr).Listing(transport.WithPeer(t.Context(), m.owner.id),
		&pb.MirrorServiceListingRequest{Container: mirroredContainer, Folder: mirroredPath, Generation: 1})
	if err == nil {
		_, err = stream.Receive()
	}
	wantCode(t, "a listing for a node of no list", err, connect.CodePermissionDenied)
	from, ctx := m.from(t)
	for p, code := range map[string]connect.Code{
		"../x": connect.CodeInvalidArgument, ".": connect.CodeInvalidArgument, "gone": connect.CodeNotFound, "dir": connect.CodeFailedPrecondition,
	} {
		_, err := from.Read(ctx, &pb.MirrorServiceReadRequest{Container: mirroredContainer, Folder: mirroredPath, Path: p})
		wantCode(t, "a Read of "+p, err, code)
	}
}

// A catch-up that fails midway leaves the copy incomplete, which it stays
// as its node restarts: its position shows it catching up, and it is served
// to no node to compare with. The next catch-up completes it.
func TestInterruptedCatchUpStaysIncomplete(t *testing.T) {
	m := newCatchUpTest(t)
	data := make([]byte, 3*catchUpBlockBytes)
	_, _ = rand.NewChaCha8([32]byte{3}).Read(data)
	writeFile(t, filepath.Join(m.ownerDir(), "db"), data, 0o600)
	writeFile(t, filepath.Join(nodefiles.SyncedFolder(m.behind.dir, mirroredContainer, mirroredPath), "stray"), []byte("never the owner's"), 0o600)
	m.calls.setOnRead(func(context.Context, *pb.MirrorServiceReadRequest) error {
		return connect.NewError(connect.CodeInternal, "storage tests: a read fails")
	})
	s, _ := m.keepCopy(t)
	eventually(t, "the catch-up reads a block", func() bool { return m.calls.reads.Load() > 0 })
	s.Close()
	if pos, err := readPosition(nodefiles.SyncedLog(m.behind.dir, mirroredContainer, mirroredPath)); err != nil || pos.state != copyPartial {
		t.Fatalf("the copy is at %+v (%v) after its catch-up failed midway, want it partial", pos, err)
	}

	again := m.behindServer(t, clock.Real())
	if ps := again.Positions(); len(ps) != 1 || !ps[0].CatchingUp || !ps[0].Differs {
		t.Fatalf("after a restart, the copy is at %+v, want it catching up, and differing", ps)
	}
	port := m.cluster.serveMirror(t, m.behind, again)
	stream, err := newMirrorClient(m.owner.h3Client(), "https://"+port.addr).Listing(transport.WithPeer(t.Context(), m.behind.id),
		&pb.MirrorServiceListingRequest{Container: mirroredContainer, Folder: mirroredPath, Generation: 1})
	if err == nil {
		_, err = stream.Receive()
	}
	wantCode(t, "a listing of a copy partly copied", err, connect.CodeFailedPrecondition)

	m.calls.setOnRead(nil)
	m.folder.setMirrors([]*pb.StorageMirror{{NodeId: m.behind.id.String(), Address: port.addr}})
	eventually(t, "the copy caught up", func() bool {
		ps := again.Positions()
		return len(ps) == 1 && !ps[0].Differs && !ps[0].CatchingUp && ps[0].Applied == m.folder.log.last()
	})
	wantSameTree(t, m.ownerDir(), nodefiles.SyncedFolder(m.behind.dir, mirroredContainer, mirroredPath))
}

// A file the owner wrote within a second of its listing keeps the copy's
// own time outside a hold, so the final pass compares it: a write the owner
// made after the copy read it, stamped with the same time, as a coarse
// clock stamps writes within one tick, is caught there. A file whose time
// had settled takes the owner's.
func TestCatchUpTakesOnlyASettledTimeOutsideAHold(t *testing.T) {
	m := newCatchUpTest(t)
	data := make([]byte, 2*catchUpBlockBytes)
	_, _ = rand.NewChaCha8([32]byte{6}).Read(data)
	fresh, settled := filepath.Join(m.ownerDir(), "fresh"), filepath.Join(m.ownerDir(), "settled")
	writeFile(t, fresh, data, 0o600)
	writeFile(t, settled, data, 0o600)
	long := time.Now().Add(-time.Hour)
	if err := os.Chtimes(settled, time.Time{}, long); err != nil {
		t.Fatal(err)
	}
	from, ctx := m.from(t)
	c := m.comparison(ctx, from)
	if _, _, err := c.round(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(m.copyDir, "settled")); err != nil || !info.ModTime().Equal(long) {
		t.Fatalf("the copy of a file whose time had settled has the time %v (%v), want the owner's, %v", info.ModTime(), err, long)
	}

	info, err := os.Stat(fresh)
	if err != nil {
		t.Fatal(err)
	}
	data[0]++
	writeFile(t, fresh, data, 0o600)
	if err := os.Chtimes(fresh, time.Time{}, info.ModTime()); err != nil {
		t.Fatal(err)
	}
	held, _, err := c.finalPass()
	if err != nil || held == nil {
		t.Fatalf("the final pass = %v, %v; want it to hold the owner's copy", held, err)
	}
	if got, err := os.ReadFile(filepath.Join(m.copyDir, "fresh")); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("after the final pass, the copy of the file written again in one tick is stale (%v)", err)
	}
}

// stuckReads is a transport whose Reads of a MirrorService wait until
// release is closed, whatever their context does: a catch-up blocked in
// one can't end before then. stuck is closed as the first comes.
type stuckReads struct {
	next           http.RoundTripper
	stuck, release chan struct{}
	once           *sync.Once
}

func (s stuckReads) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path == pbconnect.MirrorServiceReadProcedure {
		s.once.Do(func() { close(s.stuck) })
		<-s.release
	}
	return s.next.RoundTrip(req)
}

// A view that no longer lists a copy whose catch-up can't end at once
// returns without waiting for it: the daemon sets views as it applies its
// store's records. The copy closes once its catch-up returns.
func TestSetViewDoesntWaitForACatchUp(t *testing.T) {
	m := newCatchUpTest(t)
	data := make([]byte, 2*catchUpBlockBytes)
	_, _ = rand.NewChaCha8([32]byte{4}).Read(data)
	writeFile(t, filepath.Join(m.ownerDir(), "db"), data, 0o600)
	writeFile(t, filepath.Join(nodefiles.SyncedFolder(m.behind.dir, mirroredContainer, mirroredPath), "stray"), []byte("never the owner's"), 0o600)
	h3 := m.behind.h3Client()
	reads := stuckReads{next: h3.Transport, stuck: make(chan struct{}), release: make(chan struct{}), once: &sync.Once{}}
	h3.Transport = reads
	s := m.behindServerVia(t, clock.Real(), h3)
	m.stream(t, s)
	select {
	case <-reads.stuck:
	case <-time.After(patience):
		t.Fatal("the catch-up never read a block")
	}

	set := make(chan struct{})
	go func() {
		defer close(set)
		s.SetView(MirrorView{})
	}()
	select {
	case <-set:
	case <-time.After(time.Second):
		t.Error("a view that drops a copy waits for its catch-up")
	}
	close(reads.release)
	<-set
	s.closing.Wait()
	if _, err := readPosition(nodefiles.SyncedLog(m.behind.dir, mirroredContainer, mirroredPath)); err != nil {
		t.Errorf("the copy's position once its catch-up returned: %v", err)
	}
}

// A catch-up's loops that need no other node, and the hashing of a file a
// copy that catches up asks for, end with their context: a copy closed
// midway doesn't hash on to the end of a large file.
func TestCatchUpLoopsEndWithTheirContext(t *testing.T) {
	m := newCatchUpTest(t)
	data := make([]byte, 3*catchUpBlockBytes)
	_, _ = rand.NewChaCha8([32]byte{5}).Read(data)
	writeFile(t, filepath.Join(m.copyDir, "db"), data, 0o600)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	from, _ := m.from(t)
	c := m.comparison(ctx, from)

	f, err := m.copy.Open("db")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sent := 0
	if err := hashBlocks(ctx, f, func(sums [][]byte) error { sent += len(sums); return nil }); !errors.Is(err, context.Canceled) || sent != 0 {
		t.Errorf("hashing with its context ended = %v, %d blocks hashed; want context.Canceled, none", err, sent)
	}
	var theirs [][]byte
	if err := hashBlocks(t.Context(), f, func(sums [][]byte) error { theirs = append(theirs, sums...); return nil }); err != nil {
		t.Fatal(err)
	}
	rw, err := m.copy.OpenFile("db", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()
	entry := &pb.MirrorEntry{Path: "db", Size: uint64(len(data))}
	if _, err := c.copyBlocks(rw, entry, theirs, uint64(len(data))); !errors.Is(err, context.Canceled) {
		t.Errorf("comparing blocks with the context ended = %v, want context.Canceled", err)
	}
	if _, err := c.walk(); !errors.Is(err, context.Canceled) {
		t.Errorf("walking the copy with the context ended = %v, want context.Canceled", err)
	}
	if _, err := c.removeUnwanted(map[string]copyEntry{"db": {mode: syscall.S_IFREG | 0o600}}, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("removing what the owner lacks with the context ended = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(filepath.Join(m.copyDir, "db")); err != nil {
		t.Errorf("the removal went on with its context ended: %v", err)
	}
}

// Final passes whose hold runs out three times in a row, as the owner's
// container goes on writing what a pass takes longer than its hold to copy,
// rest for a minute, with no hold of the owner's calls, before the next:
// the copy is catching up throughout.
func TestFinalPassRestsAfterRunningOutOfTime(t *testing.T) {
	m := newCatchUpTest(t)
	var holds atomic.Uint64
	moving := func(stream pbconnect.MirrorServiceHoldServerStream) error {
		return stream.Send(&pb.MirrorServiceHoldResponse{Held: &pb.MirrorHold{
			OwnerId: m.owner.id.String(), Generation: 1, LogId: m.folder.log.id[:], LogNumber: m.folder.log.number, Seq: holds.Add(1),
		}})
	}
	m.calls.onHold.Store(&moving)
	writeFile(t, filepath.Join(nodefiles.SyncedFolder(m.behind.dir, mirroredContainer, mirroredPath), "stray"), []byte("never the owner's"), 0o600)
	fake := clock.NewFake(time.Now())
	s := m.behindServer(t, fake)
	m.stream(t, s)

	eventually(t, "three final passes run out of time", func() bool { return holds.Load() >= 2*finalPassTries })
	time.Sleep(100 * time.Millisecond) // the catch-up reaches its rest
	var rested time.Duration
	for holds.Load() == 2*finalPassTries {
		if rested > finalPassRest+2*time.Second {
			t.Fatalf("the catch-up still rests after %v, want %v", rested, finalPassRest)
		}
		if ps := s.Positions(); len(ps) != 1 || !ps[0].CatchingUp {
			t.Fatalf("as the catch-up rests, the copy is at %+v, want it catching up", ps)
		}
		fake.Advance(time.Second)
		rested += time.Second
		time.Sleep(10 * time.Millisecond)
	}
	if rested < finalPassRest {
		t.Fatalf("the catch-up held the owner's calls again after a rest of %v, want %v", rested, finalPassRest)
	}

	m.calls.onHold.Store(nil)
	for !caughtUp(s, m.folder.log.last()) {
		fake.Advance(time.Second)
		time.Sleep(10 * time.Millisecond)
		if rested += time.Second; rested > 3*finalPassRest {
			t.Fatal("the copy didn't catch up once the owner's holds held")
		}
	}
}

// caughtUp reports whether the one copy s keeps is the owner's at applied,
// and no longer catching up.
func caughtUp(s *MirrorServer, applied uint64) bool {
	ps := s.Positions()
	return len(ps) == 1 && !ps[0].Differs && !ps[0].CatchingUp && ps[0].Applied == applied
}

// A Hold of the owner's calls lets go of them maxHold after it holds them,
// however long its answer takes to go out.
func TestHoldEndsMaxHoldAfterItHolds(t *testing.T) {
	m := newCatchUpTest(t)
	fake := clock.NewFake(time.Now())
	done := make(chan error, 1)
	go func() {
		done <- holdFor(t.Context(), m.folder, fake, func(*pb.MirrorHold) error {
			fake.Advance(maxHold)
			return nil
		})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(patience):
		t.Fatalf("a hold whose answer took %v to go out still holds", maxHold)
	}
}

// A file the owner's container renames away between the owner's listing
// and its Read or Blocks, as SQLite does its journal, is passed over in
// that round, and the catch-up goes on: the next round takes it where it
// is then.
func TestCatchUpPassesOverAFileRenamedAwayMidway(t *testing.T) {
	for _, call := range []string{"Read", "Blocks"} {
		t.Run(call, func(t *testing.T) {
			m := newCatchUpTest(t)
			writeFile(t, filepath.Join(m.ownerDir(), "db"), []byte("the database"), 0o600)
			journal := filepath.Join(m.ownerDir(), "db-journal")
			writeFile(t, journal, []byte("a transaction"), 0o600)
			if call == "Blocks" { // the copy has a journal of its own to compare
				m.catchUp(t)
				writeFile(t, journal, []byte("another transaction"), 0o600)
			}
			var renamed atomic.Bool
			renameAway := func(p string) error {
				if p == "db-journal" && renamed.CompareAndSwap(false, true) {
					return os.Rename(journal, filepath.Join(m.ownerDir(), "db-journal-done"))
				}
				return nil
			}
			if call == "Read" {
				m.calls.setOnRead(func(_ context.Context, req *pb.MirrorServiceReadRequest) error { return renameAway(req.GetPath()) })
			} else {
				onBlocks := func(req *pb.MirrorServiceBlocksRequest) error { return renameAway(req.GetPath()) }
				m.calls.onBlocks.Store(&onBlocks)
			}
			m.catchUp(t)
			if !renamed.Load() {
				t.Fatalf("the catch-up never called %s for the journal", call)
			}
			wantSameTree(t, m.ownerDir(), m.copyDir)
		})
	}
}

// A file under several names whose first name the owner's container
// renames away between the owner's listing and its Read is passed over
// under each of its names in that round.
func TestCatchUpPassesOverAFileUnderSeveralNamesRenamedAwayMidway(t *testing.T) {
	m := newCatchUpTest(t)
	db := filepath.Join(m.ownerDir(), "db")
	writeFile(t, db, []byte("the database"), 0o600)
	if err := os.Link(db, filepath.Join(m.ownerDir(), "db-link")); err != nil {
		t.Fatal(err)
	}
	var renamed atomic.Bool
	m.calls.setOnRead(func(_ context.Context, req *pb.MirrorServiceReadRequest) error {
		if req.GetPath() == "db" && renamed.CompareAndSwap(false, true) {
			return os.Rename(db, filepath.Join(m.ownerDir(), "db-done"))
		}
		return nil
	})
	from, ctx := m.from(t)
	if _, _, err := m.comparison(ctx, from).round(); err != nil {
		t.Fatal(err)
	}
	if !renamed.Load() {
		t.Fatal("the round never read db")
	}
	m.catchUp(t)
	wantSameTree(t, m.ownerDir(), m.copyDir)
}

// A file whose folder the owner's container replaces with a file between
// the owner's listing and its Read is passed over in that round too.
func TestCatchUpPassesOverAFileWhoseFolderBecameAFile(t *testing.T) {
	m := newCatchUpTest(t)
	cache := filepath.Join(m.ownerDir(), "cache")
	writeFile(t, filepath.Join(cache, "page"), []byte("a page"), 0o600)
	var replaced atomic.Bool
	m.calls.setOnRead(func(_ context.Context, req *pb.MirrorServiceReadRequest) error {
		if req.GetPath() == "cache/page" && replaced.CompareAndSwap(false, true) {
			if err := os.RemoveAll(cache); err != nil {
				return err
			}
			return os.WriteFile(cache, []byte("no longer a folder"), 0o600)
		}
		return nil
	})
	m.catchUp(t)
	if !replaced.Load() {
		t.Fatal("the catch-up never read the page")
	}
	wantSameTree(t, m.ownerDir(), m.copyDir)
}

// A file whose read comes short, as the owner's container cut it after the
// listing, isn't taken as the owner's in that round: it doesn't get the
// owner's time, and the next round compares it again.
func TestCatchUpPassesOverAFileCutMidway(t *testing.T) {
	m := newCatchUpTest(t)
	data := make([]byte, 2*catchUpBlockBytes)
	_, _ = rand.NewChaCha8([32]byte{4}).Read(data)
	db := filepath.Join(m.ownerDir(), "db")
	writeFile(t, db, data, 0o600)
	listed, err := os.Stat(db)
	if err != nil {
		t.Fatal(err)
	}
	m.calls.setOnRead(func(_ context.Context, req *pb.MirrorServiceReadRequest) error {
		if req.GetBlock() == 0 {
			return os.Truncate(db, catchUpBlockBytes/2)
		}
		return nil
	})
	from, ctx := m.from(t)
	if _, _, err := m.comparison(ctx, from).round(); err != nil {
		t.Fatal(err)
	}
	ours, err := os.Stat(filepath.Join(m.copyDir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	if ours.ModTime().Equal(listed.ModTime()) {
		t.Errorf("the copy's file, read short, has the owner's time as listed, %v: the next round would pass it over", listed.ModTime())
	}
}

// A listing that names a file twice is refused.
func TestCatchUpRefusesAListingWithAFileTwice(t *testing.T) {
	m := newCatchUpTest(t)
	writeFile(t, filepath.Join(m.ownerDir(), "db"), []byte("x"), 0o600)
	twice := func(stream pbconnect.MirrorServiceListingServerStream) error {
		file := &pb.MirrorEntry{Path: "db", Mode: syscall.S_IFREG | 0o600, Size: 1}
		return stream.Send(&pb.MirrorServiceListingResponse{Entries: []*pb.MirrorEntry{{Path: ".", Mode: syscall.S_IFDIR | 0o700}, file, file}})
	}
	m.calls.onListing.Store(&twice)
	from, ctx := m.from(t)
	if _, _, err := m.comparison(ctx, from).catchUp(); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("a catch-up from a listing that names db twice: %v, want it refused", err)
	}
}

// Under the hold the owner's copy stands still: a file gone, or cut short,
// between the final pass's listing and its Read is an error, not one to
// pass over.
func TestFinalPassFailsOnAFileThatChangesUnderTheHold(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(path string) error
	}{
		{"gone", os.Remove},
		{"cut", func(path string) error { return os.Truncate(path, catchUpBlockBytes/2) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newCatchUpTest(t)
			db := filepath.Join(m.ownerDir(), "db")
			writeFile(t, db, make([]byte, 2*catchUpBlockBytes), 0o600)
			var changed atomic.Bool
			m.calls.setOnRead(func(_ context.Context, req *pb.MirrorServiceReadRequest) error {
				if changed.CompareAndSwap(false, true) {
					return tc.change(db)
				}
				return nil
			})
			from, ctx := m.from(t)
			_, _, err := m.comparison(ctx, from).finalPass()
			if err == nil || errors.Is(err, errChangedMeanwhile) {
				t.Fatalf("a final pass whose file changed under the hold: %v, want an error", err)
			}
		})
	}
}

// An owner's folder that can't be written, but by its owner's account
// still changes, is caught up with again: each round can write in the
// copy's folder, and gives it the owner's mode after.
func TestCatchUpWritesInAFolderThatCantBeWritten(t *testing.T) {
	m := newCatchUpTest(t)
	own := m.ownerDir()
	t.Cleanup(func() { _ = os.Chmod(own, 0o700); _ = os.Chmod(m.copyDir, 0o700) })
	writeFile(t, filepath.Join(own, "a"), []byte("a"), 0o600)
	if err := os.Chmod(own, 0o555); err != nil {
		t.Fatal(err)
	}
	m.catchUp(t)
	if err := os.Chmod(own, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(own, "b"), []byte("b"), 0o600)
	if err := os.Chmod(own, 0o555); err != nil {
		t.Fatal(err)
	}
	m.catchUp(t)
	wantSameTree(t, own, m.copyDir)
}
