package storage

import (
	"context"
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
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// moveTest is a Synced folder whose owner moves between the two nodes of
// its list, a and b. Each runs a daemon's MirrorServer, which keeps the
// node's copy for the other node and serves it, and a storage-client, which
// holds the copy while the node owns the folder.
type moveTest struct {
	cluster *testCluster
	a, b    *moveNode
}

// moveNode is a node of a moveTest.
type moveNode struct {
	*testNode
	name   string  // as the page names it
	client *client // its storage-client
	server *MirrorServer
	addr   string      // where its server is served, as long as the test runs
	port   *testPort   // that serves it now
	calls  mirrorCalls // that its server has answered
}

func newMoveTest(t *testing.T) *moveTest {
	t.Helper()
	m := &moveTest{cluster: newTestCluster(t)}
	nodes := map[uuid.UUID]*moveNode{}
	addressOf := func(id uuid.UUID) (string, bool) {
		n, ok := nodes[id]
		if !ok {
			return "", false
		}
		return n.addr, true
	}
	for name, at := range map[string]**moveNode{"hub1": &m.a, "nuc-office": &m.b} {
		n := &moveNode{testNode: m.cluster.node(t), name: name}
		var local pbconnect.StorageClientServiceClient
		n.client, local = storageClientAt(t, n.dir, n.h3Client())
		n.server = NewMirrorServer(MirrorConfig{
			Dir: n.dir, Self: n.id,
			Claim: func(container string, _ time.Time) error {
				return os.MkdirAll(nodefiles.SyncedDir(n.dir, container), 0o700)
			},
			Hold: ClientHold(local), Nodes: n.h3Client(), AddressOf: addressOf, Clock: clock.Real(), Log: slog.New(slog.DiscardHandler),
		})
		t.Cleanup(n.server.Close)
		m.serve(t, n)
		nodes[n.id] = n
		*at = n
	}
	return m
}

// serve serves n's MirrorServer, as its daemon does, counting the calls it
// answers: on a loopback port at first, and on that port again after, as
// once the node is back.
func (m *moveTest) serve(t *testing.T, n *moveNode) {
	t.Helper()
	addr := n.addr
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	n.port = m.cluster.serveServices(t, addr, n.testNode, func(rpc *connect.Server) {
		pbconnect.RegisterMirrorServiceHandler(rpc, countingMirror{MirrorServer: n.server, calls: &n.calls})
	}, identityWrap)
	n.addr = n.port.addr
}

// other is the node of the list that n isn't.
func (m *moveTest) other(n *moveNode) *moveNode {
	if n == m.a {
		return m.b
	}
	return m.a
}

// view sets n's view of the folder: owner owns it at generation, and the
// list names both nodes. It returns once a copy the view no longer lists
// is closed.
func (m *moveTest) view(n, owner *moveNode, generation uint64) {
	m.viewListing(n, owner, generation, m.a, m.b)
}

// viewListing is view, with the list naming listed.
func (m *moveTest) viewListing(n, owner *moveNode, generation uint64, listed ...*moveNode) {
	var nodes []uuid.UUID
	for _, l := range listed {
		nodes = append(nodes, l.id)
	}
	n.server.SetView(MirrorView{mirroredContainer: {Owner: owner.id, Generation: generation, Folders: []string{mirroredPath}, Nodes: nodes}})
	n.server.closing.Wait()
}

// previousOwner is what a node's mount names as the folder's previous
// owner.
type previousOwner int

const (
	noPrevious    previousOwner = iota // none
	otherPrevious                      // the other node of the list
	otherGone                          // the other node, which the cluster counts gone
	otherUnlisted                      // the other node, which the list no longer names: no mirror
)

// synced is the Synced folder as n's mount has it once n owns it at
// generation: with the other node as its mirror, unless the list no longer
// names it, and its previous owner as previous says.
func (m *moveTest) synced(n *moveNode, generation uint64, previous previousOwner) *pb.StorageSynced {
	o := m.other(n)
	mirror := &pb.StorageMirror{NodeId: o.id.String(), Address: o.addr, NodeName: o.name}
	s := &pb.StorageSynced{Paths: []string{mirroredPath}, Generation: generation, OwnerId: n.id.String(), Mirrors: []*pb.StorageMirror{mirror}}
	switch previous {
	case otherPrevious:
		s.Previous = mirror
	case otherGone:
		s.Previous, s.PreviousGone = mirror, true
	case otherUnlisted:
		s.Mirrors, s.Previous = nil, mirror
	}
	return s
}

// open opens n's copy, as its mount does once n owns the folder at
// generation (synced), which passes the mount's check. n's storage-client
// holds the folder, which closes as the test ends, unless close closed it
// first.
func (m *moveTest) open(t *testing.T, n *moveNode, generation uint64, previous previousOwner) (f *mirroredFolder, close func() error, err error) {
	t.Helper()
	synced := m.synced(n, generation, previous)
	if err := checkSynced(synced); err != nil {
		t.Fatalf("the mount's check refuses %v: %v", synced, err)
	}
	if f, err = openOwned(n.testNode, n.dir, slog.New(slog.DiscardHandler), synced, clock.Real()); err != nil {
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
func (m *moveTest) mustOpen(t *testing.T, n *moveNode, generation uint64, previous previousOwner) (*mirroredFolder, func() error) {
	t.Helper()
	f, close, err := m.open(t, n, generation, previous)
	if err != nil {
		t.Fatal(err)
	}
	return f, close
}

// step has n's storage-client take one step of a mount of the folder, as
// once n owns it at generation (synced), and returns the mount's status
// then. It is for a mount that waits: a copy that opens is mounted.
func (m *moveTest) step(t *testing.T, n *moveNode, generation uint64, previous previousOwner) *pb.StorageMountStatus {
	t.Helper()
	mount := n.client.newMount(wantedMount{container: mirroredContainer, folders: []wantedFolder{{path: mirroredPath, synced: m.synced(n, generation, previous)}}})
	mount.step()
	return mount.status()
}

// wantWaiting fails the test unless st, a mount's status, is PENDING, with
// detail.
func wantWaiting(t *testing.T, st *pb.StorageMountStatus, detail string) {
	t.Helper()
	if st.GetState() != pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING || st.GetDetail() != detail {
		t.Fatalf("the mount is %v, %q; want PENDING, %q", st.GetState(), st.GetDetail(), detail)
	}
}

// positionOn returns n's copy's position, as its file holds it.
func (m *moveTest) positionOn(t *testing.T, n *moveNode) copyPosition {
	t.Helper()
	pos, err := readPosition(nodefiles.SyncedLog(n.dir, mirroredContainer, mirroredPath))
	if err != nil {
		t.Fatal(err)
	}
	return pos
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
	fa, closeA := m.mustOpen(t, m.a, 1, noPrevious)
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

	fb, _ := m.mustOpen(t, m.b, 2, otherPrevious)
	wantSameTree(t, m.a.copyDir(), m.b.copyDir())
	if logs, listings := m.a.calls.logs.Load(), m.a.calls.listings.Load(); logs != 1 || listings != 0 {
		t.Errorf("b asked a for its log %d times, and its listing %d times; want its log once alone", logs, listings)
	}
	if fb.log.number != 1 || fb.log.last() != 0 {
		t.Errorf("b's log is number %d, up to call %d; want a new log, 1, with no call", fb.log.number, fb.log.last())
	}
}

// A list edit that drops the owner, its node connected, moves the folder
// as any planned move does. The old owner is no mirror of the new owner's,
// but keeps its copy, which its view still lists, for the new owner to take
// the calls its copy lacks from that node's log: those logged after the new
// owner's copy refused its stream, a sync's too, which returned with no
// other copy live.
func TestNewOwnerTakesTheLogOfAnOwnerTheListDropped(t *testing.T) {
	m := newMoveTest(t)
	fa, fh, closeA := m.start(t)
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: fh})
	m.viewListing(m.b, m.b, 2, m.b)
	late := mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "late", Flags: writable, Mode: 0o640}).GetHandle()
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: late, Data: []byte("synced as the list dropped a")})
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: late})
	if !fa.position().GetNotSynced() {
		t.Fatal("a's sync returned with b's copy live")
	}
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: late})
	m.viewListing(m.a, m.b, 2, m.b)
	if err := closeA(); err != nil {
		t.Fatal(err)
	}

	m.mustOpen(t, m.b, 2, otherUnlisted)
	wantSameTree(t, m.a.copyDir(), m.b.copyDir())
	if logs, listings := m.a.calls.logs.Load(), m.a.calls.listings.Load(); logs != 1 || listings != 0 {
		t.Errorf("b asked a for its log %d times, and its listing %d times; want its log once alone", logs, listings)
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

	m.mustOpen(t, m.b, 2, otherPrevious)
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
	setState(t, positionPath(m.a.dir), copyDirty)

	m.mustOpen(t, m.b, 2, otherPrevious)
	wantSameTree(t, m.a.copyDir(), m.b.copyDir())
	if logs, listings := m.a.calls.logs.Load(), m.a.calls.listings.Load(); logs != 1 || listings == 0 {
		t.Errorf("b asked a for its log %d times, and its listing %d times; want its log once, then its listing", logs, listings)
	}
}

// setState sets the state of the position in the position file at path,
// as a copy's process that stopped before it was synced leaves it dirty,
// and one whose copy lost its owner's open files, differing.
func setState(t *testing.T, path string, state copyState) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pos, err := decodePosition(b)
	if err != nil {
		t.Fatal(err)
	}
	pos.state = state
	if err := os.WriteFile(path, encodePosition(pos), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A new owner waits while the previous owner still has its copy in use, as
// while its container stops there: its mount says what for.
func TestNewOwnerWaitsWhileThePreviousOwnerHasItsCopy(t *testing.T) {
	m := newMoveTest(t)
	_, _, closeA := m.start(t)
	m.cutOff()
	m.view(m.a, m.b, 2)
	wantWaiting(t, m.step(t, m.b, 2, otherPrevious), "waiting for hub1")
	m.letGo(t, closeA)
	m.mustOpen(t, m.b, 2, otherPrevious)
	wantSameTree(t, m.a.copyDir(), m.b.copyDir())
}

// A new owner whose copy must be compared doesn't compare it while the
// previous owner's container may still run there: while that node's view
// still has it own the folder, or its storage-client still holds its copy.
// The mount waits, and the copy is as it was.
func TestNewOwnerDoesntCompareWhileThePreviousOwnerRuns(t *testing.T) {
	m := newMoveTest(t)
	fa, fh, closeA := m.start(t)
	m.cutOff()
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: 4, Data: []byte(" and more")})
	setState(t, positionPath(m.b.dir), copyDiffers)
	before := m.positionOn(t, m.b)

	wantWaiting(t, m.step(t, m.b, 2, otherPrevious), "waiting for hub1")
	m.view(m.a, m.b, 2)
	wantWaiting(t, m.step(t, m.b, 2, otherPrevious), "waiting for hub1")
	if got := m.positionOn(t, m.b); got != before {
		t.Fatalf("b's copy is at %+v after its takeover waited, want %+v, as it was", got, before)
	}

	m.letGo(t, closeA)
	m.mustOpen(t, m.b, 2, otherPrevious)
	wantSameTree(t, m.a.copyDir(), m.b.copyDir())
}

// A new owner whose previous owner the cluster counts gone starts on its
// own copy: what that node wrote past it is lost.
func TestNewOwnerStartsAloneWithThePreviousOwnerGone(t *testing.T) {
	m := newMoveTest(t)
	fa, _, closeA := m.start(t)
	m.cutOff()
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "lost", Mode: 0o750})
	m.letGo(t, closeA)
	m.a.port.stop()

	m.mustOpen(t, m.b, 2, otherGone)
	if _, err := os.Lstat(filepath.Join(m.b.copyDir(), "lost")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("b's copy has what a wrote after it was cut off: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(m.b.copyDir(), "file")); err != nil {
		t.Errorf("b's copy lost what it had: %v", err)
	}
}

// A new owner that can't reach its previous owner, which the cluster
// doesn't count gone, waits for it, as on a planned move whose old node
// restarts: it takes its log once that node answers again.
func TestNewOwnerRetriesAPreviousOwnerItCantReach(t *testing.T) {
	m := newMoveTest(t)
	fa, fh, closeA := m.start(t)
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: fh})
	m.cutOff()
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "late", Mode: 0o750})
	m.letGo(t, closeA)
	m.a.port.stop()

	wantWaiting(t, m.step(t, m.b, 2, otherPrevious), "can't reach hub1")
	if pos := m.positionOn(t, m.b); pos.owner == m.b.id {
		t.Fatalf("b's copy is at %+v, as its own, with its previous owner not reached", pos)
	}
	m.serve(t, m.a)
	m.mustOpen(t, m.b, 2, otherPrevious)
	wantSameTree(t, m.a.copyDir(), m.b.copyDir())
	if logs, listings := m.a.calls.logs.Load(), m.a.calls.listings.Load(); logs != 1 || listings != 0 {
		t.Errorf("a answered b's ask for its log %d times, and for its listing %d times; want its log once alone", logs, listings)
	}
}

// cutMidway has n's server answer no Read once one comes: its port stops as
// it does, as when the node goes away midway through a comparison.
func (m *moveTest) cutMidway(n *moveNode) {
	stop := n.port.stop
	n.calls.setOnRead(func(ctx context.Context, _ *pb.MirrorServiceReadRequest) error {
		go stop()
		select {
		case <-ctx.Done():
		case <-time.After(patience):
		}
		return errors.New("storage tests: the node went away")
	})
}

// A takeover whose stream to the previous owner drops midway through its
// comparison leaves the new owner's copy incomplete: its mount waits, and
// the copy never starts as the owner's, not even once the cluster counts
// the previous owner gone. The node's positions show the copy incomplete
// meanwhile, so the leader can move the container to a complete copy. The
// takeover completes once that node answers again; the storage-client
// then reports the copy.
func TestTakeoverCutOffMidwayLeavesItsCopyIncomplete(t *testing.T) {
	m := newMoveTest(t)
	fa, fh, closeA := m.start(t)
	m.cutOff()
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: 4, Data: []byte(" and more")})
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: fh})
	m.letGo(t, closeA)
	m.cutMidway(m.a)

	wantWaiting(t, m.step(t, m.b, 2, otherPrevious), "can't reach hub1")
	if pos := m.positionOn(t, m.b); pos.state != copyPartial || pos.owner != m.a.id {
		t.Fatalf("b's copy is at %+v after its comparison was cut off, want a's calls, partial", pos)
	}
	wantWaiting(t, m.step(t, m.b, 2, otherGone), "copy incomplete")
	if pos := m.positionOn(t, m.b); pos.state != copyPartial || pos.owner != m.a.id {
		t.Fatalf("b's copy is at %+v with its previous owner gone, want it still partial", pos)
	}
	if ps := m.b.server.Positions(); len(ps) != 1 || ps[0].Owner != m.a.id || ps[0].Generation != 1 || !ps[0].CatchingUp {
		t.Fatalf("b reports its copies at %+v as its mount waits, want its copy of a's calls, incomplete", ps)
	}

	m.a.calls.setOnRead(nil)
	m.serve(t, m.a)
	m.mustOpen(t, m.b, 2, otherPrevious)
	wantSameTree(t, m.a.copyDir(), m.b.copyDir())
	if ps := m.b.server.Positions(); len(ps) != 0 {
		t.Errorf("b's mirror server reports %+v of the copy its storage-client has open, want none", ps)
	}
}

// A takeover whose storage-client stops midway through its comparison, as
// on a deploy, leaves the new owner's copy incomplete: the copy never
// starts as the owner's, and the next start takes it over.
func TestTakeoverStoppedMidwayLeavesItsCopyIncomplete(t *testing.T) {
	m := newMoveTest(t)
	fa, fh, closeA := m.start(t)
	m.cutOff()
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: 4, Data: []byte(" and more")})
	mustCall(t, fa, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: fh})
	m.letGo(t, closeA)
	m.a.calls.setOnRead(func(ctx context.Context, _ *pb.MirrorServiceReadRequest) error {
		m.b.client.endCalls()
		<-ctx.Done()
		return ctx.Err()
	})

	if st := m.step(t, m.b, 2, otherPrevious); st.GetState() != pb.StorageMountState_STORAGE_MOUNT_STATE_PENDING {
		t.Fatalf("the mount is %v, %q, as its storage-client stopped, want PENDING", st.GetState(), st.GetDetail())
	}
	if pos := m.positionOn(t, m.b); pos.state != copyPartial || pos.owner != m.a.id {
		t.Fatalf("b's copy is at %+v after its storage-client stopped, want a's calls, partial", pos)
	}

	m.a.calls.setOnRead(nil)
	m.mustOpen(t, m.b, 2, otherPrevious)
	wantSameTree(t, m.a.copyDir(), m.b.copyDir())
}

// An owner that was cut off, and wrote on, finds the folder owned by
// another node at a newer generation as it returns: its copy catches up
// with the new owner's by comparison, which throws away what it wrote, and
// the log it kept as owner goes.
func TestReturningOwnerCatchesUpByComparison(t *testing.T) {
	m := newMoveTest(t)
	fa, _, closeA := m.start(t)
	m.cutOff()
	fb, _ := m.mustOpen(t, m.b, 2, noPrevious)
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
	m.mustOpen(t, m.b, 2, otherPrevious)
	wantSameTree(t, m.a.copyDir(), m.b.copyDir())
	if logs, listings := m.a.calls.logs.Load(), m.a.calls.listings.Load(); logs != 1 || listings != 0 {
		t.Errorf("b asked a for its log %d times, and its listing %d times; want its log once alone", logs, listings)
	}
}
