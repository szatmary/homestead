package replication

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/nodetest"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/secretname"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/store/storetest"
	"github.com/szatmary/homestead/internal/transport"
)

// start is the fake wall-clock time at which every node's clock begins.
var start = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

// patience bounds every wait on another goroutine. A wait that runs out fails
// the test.
const patience = 10 * time.Second

// beyondDrift is further ahead than a receiving clock accepts.
const beyondDrift = hlc.MaxDrift + time.Minute

// testNode is a member of a test cluster, with its own store and a clock on
// its own fake wall clock.
type testNode struct {
	*nodetest.Node
	storetest.Fixture
	wall *clock.Fake
}

func newTestNode(t *testing.T, c *nodetest.Cluster) testNode {
	t.Helper()
	n := c.AddNode(t)
	wall := clock.NewFake(start)
	return testNode{Node: n, Fixture: storetest.NewFor(t, n.ID, wall), wall: wall}
}

// pair is two members of one test cluster: server serves this package's
// Server on loopback, behind transport.RequireNode, and caller calls it.
// Each one's store holds an approved, leader-eligible node record of the
// other, so each end's check of the other passes.
type pair struct {
	cluster        *nodetest.Cluster
	server, caller testNode
	sv             *Server
	leading        atomic.Bool           // what the server's isLeader reports; true at first
	levelErr       atomic.Pointer[error] // what the server's checkLevel returns; nil at first
	skewed         skewLog               // the server's markSkewed calls
	calls          callLog               // the procedures the caller's client called
	client         pbconnect.PeerServiceClient
}

// newPair makes a pair. Each configure function runs before the server
// starts serving.
func newPair(t *testing.T, configure ...func(*pair)) *pair {
	t.Helper()
	p := &pair{cluster: nodetest.New(t)}
	p.server, p.caller = newTestNode(t, p.cluster), newTestNode(t, p.cluster)
	p.leading.Store(true)
	p.levelErr.Store(new(error))
	p.sv = NewServer(p.server.Store, p.server.Clock, p.leading.Load, p.skewed.mark, p.checkLevel)
	putNode(t, p.server, p.caller.ID, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
	putNode(t, p.caller, p.server.ID, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
	for _, c := range configure {
		c(p)
	}

	rpc := connect.NewServer()
	pbconnect.RegisterPeerServiceHandler(rpc, peerService{p.sv})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	addr := p.server.Serve(t, mux)
	p.client = pbconnect.NewPeerServiceClient(connect.NewClient(connecthttp.NewTransport(p.caller.Client(), "https://"+addr), p.calls.intercept))
	return p
}

// checkLevel is the server's check of the caller's data level: levelErr.
func (p *pair) checkLevel(uuid.UUID) error { return *p.levelErr.Load() }

// ctx is the context for the caller's own calls to the server, outside
// MergeWith and Follow, which name the peer themselves.
func (p *pair) ctx(t *testing.T) context.Context {
	return transport.WithPeer(t.Context(), p.server.ID)
}

// mergeWith merges the caller's store with the server's, as the caller.
func (p *pair) mergeWith(t *testing.T) error {
	return p.mergeVia(t, p.client)
}

// mergeVia is mergeWith through client.
func (p *pair) mergeVia(t *testing.T, client pbconnect.PeerServiceClient) error {
	return MergeWith(t.Context(), p.caller.Store, p.caller.Clock, p.server.ID, client)
}

// push sends recs to the server with PushRecords, as the caller.
func (p *pair) push(t *testing.T, recs ...store.Record) error {
	m := &pb.PushRecordsRequest{}
	for _, r := range recs {
		m.Records = append(m.Records, ToProto(r))
	}
	_, err := p.client.PushRecords(p.ctx(t), m)
	return err
}

// peerService is PeerService as a daemon serves it, for the calls this
// package answers.
type peerService struct{ *Server }

func (peerService) Heartbeat(context.Context, *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, "replication tests serve no heartbeats")
}

func (peerService) RenewCert(context.Context, *pb.RenewCertRequest) (*pb.RenewCertResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, "replication tests serve no renewals")
}

func (peerService) Members(context.Context, *pb.MembersRequest, pbconnect.PeerServiceMembersServerStream) error {
	return connect.NewError(connect.CodeUnimplemented, "replication tests serve no member list")
}

func (peerService) SecretValue(context.Context, *pb.SecretValueRequest) (*pb.SecretValueResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, "replication tests serve no secret values")
}

func (peerService) Leave(context.Context, *pb.LeaveRequest) (*pb.LeaveResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, "replication tests serve no leaving")
}

func (peerService) MoveClusterFoldersOff(context.Context, *pb.MoveClusterFoldersOffRequest) (*pb.MoveClusterFoldersOffResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, "replication tests move no containers")
}

func (peerService) IssueSetupCode(context.Context, *pb.IssueSetupCodeRequest) (*pb.IssueSetupCodeResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, "replication tests issue no setup codes")
}

func (peerService) OldImages(context.Context, *pb.OldImagesRequest) (*pb.OldImagesResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, "replication tests keep no images")
}

func (peerService) RemoveOldImages(context.Context, *pb.RemoveOldImagesRequest) (*pb.RemoveOldImagesResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, "replication tests keep no images")
}

func (peerService) PullImage(context.Context, *pb.PullImageRequest) (*pb.PullImageResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, "replication tests keep no images")
}

func (peerService) ImageDigests(context.Context, *pb.ImageDigestsRequest) (*pb.ImageDigestsResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, "replication tests keep no images")
}

func (peerService) InstallRelease(context.Context, *pb.InstallReleaseRequest, pbconnect.PeerServiceInstallReleaseServerStream) error {
	return connect.NewError(connect.CodeUnimplemented, "replication tests install no release")
}

func (peerService) Log(context.Context, *pb.PeerLogRequest, pbconnect.PeerServiceLogServerStream) error {
	return connect.NewError(connect.CodeUnimplemented, "replication tests run no containers")
}

func (peerService) KeepLog(context.Context, *pb.KeepLogRequest) (*pb.KeepLogResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, "replication tests keep no logs")
}

func (peerService) GitSSH(context.Context, pbconnect.PeerServiceGitSSHServerStream) error {
	return connect.NewError(connect.CodeUnimplemented, "replication tests carry no SSH")
}

func (peerService) RecipePushed(context.Context, *pb.RecipePushedRequest) (*pb.RecipePushedResponse, error) {
	return nil, connect.NewError(connect.CodeUnimplemented, "replication tests build no recipes")
}

func (peerService) BuildImage(context.Context, pbconnect.PeerServiceBuildImageServerStream) error {
	return connect.NewError(connect.CodeUnimplemented, "replication tests build no images")
}

// skewLog records the peers that markSkewed was called for.
type skewLog struct {
	mu    sync.Mutex
	peers []uuid.UUID
}

func (l *skewLog) mark(peer uuid.UUID) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.peers = append(l.peers, peer)
}

func (l *skewLog) all() []uuid.UUID {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.peers)
}

// callLog records the procedure of every call a client makes.
type callLog struct {
	mu    sync.Mutex
	procs []string
}

func (l *callLog) intercept(next connect.ClientFunc) connect.ClientFunc {
	return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
		l.mu.Lock()
		l.procs = append(l.procs, spec.Procedure)
		l.mu.Unlock()
		return next(ctx, spec)
	}
}

func (l *callLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.procs)
}

// following is a Follow call that the caller runs in the background.
type following struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error // what Follow returned, once done is closed
}

// follow starts the caller following the server. The test's cleanup ends it.
func (p *pair) follow(t *testing.T) *following {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	f := &following{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(f.done)
		f.err = Follow(ctx, p.caller.Store, p.caller.Clock, p.server.ID, p.client)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-f.done:
		case <-time.After(patience):
			t.Error("Follow did not return once its context was canceled")
		}
	})
	return f
}

// wait returns what Follow returned.
func (f *following) wait(t *testing.T) error {
	t.Helper()
	select {
	case <-f.done:
		return f.err
	case <-time.After(patience):
		t.Fatal("gave up waiting for Follow to return")
		panic("unreachable")
	}
}

// The records these tests replicate, where any record would do, are the
// cluster's own secrets, each a test's name under secretname.SystemPrefix:
// records.Check asks of one only that it decodes, names a data key and
// holds a sealed value, so it can carry any test value. The value is not
// sealed; nothing here opens it.

// dataKeyID is the data key the test secrets name.
const dataKeyID = "0123456789abcdef0123456789abcdef"

// secretKey is the store key of the test secret name.
func secretKey(name string) store.Key { return records.SecretKey(secretname.SystemPrefix + name) }

// secretUnder returns the record of the test secret name, holding value,
// under the data key keyID.
func secretUnder(name, value, keyID string) *pb.SecretRecord {
	return &pb.SecretRecord{Name: secretname.SystemPrefix + name, Sealed: []byte(value), DataKeyId: keyID, System: true}
}

// secret returns the record of the test secret name, holding value.
func secret(name, value string) *pb.SecretRecord { return secretUnder(name, value, dataKeyID) }

// secretValue returns the encoding of secret(name, value).
func secretValue(t *testing.T, name, value string) []byte {
	t.Helper()
	return encode(t, secret(name, value))
}

func nodeKey(id uuid.UUID) store.Key { return store.Key{Kind: store.KindNode, ID: id.String()} }

// put writes m at k on n, as a write of n's own, and returns the record.
func put(t *testing.T, n testNode, k store.Key, m proto.Message, sticky bool) store.Record {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	r, err := n.Store.Put(n.Clock, k, b, sticky)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// putSecret writes the secret name, holding value, on n.
func putSecret(t *testing.T, n testNode, name, value string) store.Record {
	t.Helper()
	return put(t, n, secretKey(name), secret(name, value), false)
}

// putNode writes the node record of id on n. A REMOVED record is sticky, as
// it must be.
func putNode(t *testing.T, n testNode, id uuid.UUID, state pb.NodeState, priority pb.Priority) store.Record {
	t.Helper()
	return put(t, n, nodeKey(id), recordstest.Node(t, id, state, priority), state == pb.NodeState_NODE_STATE_REMOVED)
}

// deleteRecord writes a deletion marker at k on n.
func deleteRecord(t *testing.T, n testNode, k store.Key) store.Record {
	t.Helper()
	r, err := n.Store.Delete(n.Clock, k)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// encode returns the encoding of m.
func encode(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func digest(t *testing.T, s *store.Store) []store.DigestEntry {
	t.Helper()
	d, err := s.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// all returns every record in s, deletion markers included.
func all(t *testing.T, s *store.Store) []store.Record {
	t.Helper()
	recs, err := s.NewerThan(nil)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

// current returns the record s holds at k, a deletion marker included.
func current(t *testing.T, s *store.Store, k store.Key) store.Record {
	t.Helper()
	for _, r := range all(t, s) {
		if r.Key == k {
			return r
		}
	}
	t.Fatalf("the store holds no record at %s/%s", k.Kind, k.ID)
	panic("unreachable")
}

// holds reports whether s holds each of want, at its stamp.
func holds(t *testing.T, s *store.Store, want ...store.Record) bool {
	t.Helper()
	entries := digest(t, s)
	for _, r := range want {
		if !slices.Contains(entries, store.DigestEntry{Key: r.Key, Stamp: r.Stamp, Sticky: r.Sticky}) {
			return false
		}
	}
	return true
}

// waitUntilHolds waits until s holds each of want, at its stamp.
func waitUntilHolds(t *testing.T, s *store.Store, want ...store.Record) {
	t.Helper()
	written, cancel := s.Subscribe()
	defer cancel()
	timeout := time.After(patience)
	for !holds(t, s, want...) {
		select {
		case _, ok := <-written:
			if !ok {
				t.Fatal("the store closed while waiting for records to arrive")
			}
		case <-timeout:
			t.Fatalf("gave up waiting for the store to hold %+v", want)
		}
	}
}

// wantUnchanged fails the test unless s, whose store it is, still holds
// exactly before.
func wantUnchanged(t *testing.T, whose string, s *store.Store, before []store.Record) {
	t.Helper()
	if got := all(t, s); !reflect.DeepEqual(got, before) {
		t.Errorf("the %s's store changed: %+v, want %+v", whose, got, before)
	}
}

// wantCode fails the test unless err carries code and contains each of words.
func wantCode(t *testing.T, err error, code connect.Code, words ...string) {
	t.Helper()
	if connect.CodeOf(err) != code {
		t.Fatalf("err = %v, want code %v", err, code)
	}
	for _, w := range words {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q does not contain %q", err, w)
		}
	}
}

func TestMergeWithConverges(t *testing.T) {
	p := newPair(t)
	removedNode := uuid.New()

	// Records only one side holds.
	putSecret(t, p.server, "server-only", "s")
	putSecret(t, p.caller, "caller-only", "c")
	// Conflicting versions of one key, some won on each side: the later
	// stamp wins...
	type conflict struct{ winner, loser store.Record }
	var conflicts []conflict
	serverEarlier := putSecret(t, p.server, "caller-wins", "server")
	callerEarlier := putSecret(t, p.caller, "server-wins", "caller")
	callerUndeleted := putSecret(t, p.caller, "deleted-by-server", "caller")
	p.server.wall.Advance(time.Second)
	p.caller.wall.Advance(time.Second)
	conflicts = append(conflicts,
		conflict{putSecret(t, p.caller, "caller-wins", "caller"), serverEarlier},
		conflict{putSecret(t, p.server, "server-wins", "server"), callerEarlier},
		conflict{deleteRecord(t, p.server, secretKey("deleted-by-server")), callerUndeleted},
	)
	// ...unless the earlier one is sticky: a removal is permanent.
	removed := putNode(t, p.server, removedNode, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL)
	p.caller.wall.Advance(time.Minute)
	conflicts = append(conflicts, conflict{removed, putNode(t, p.caller, removedNode, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)})
	for _, c := range conflicts {
		if !store.Wins(c.winner, c.loser) {
			t.Fatalf("fixture: at %s/%s, store.Wins picks %+v over %+v", c.winner.Key.Kind, c.winner.Key.ID, c.loser, c.winner)
		}
	}

	if err := p.mergeWith(t); err != nil {
		t.Fatal(err)
	}

	if got, want := digest(t, p.caller.Store), digest(t, p.server.Store); !slices.Equal(got, want) {
		t.Fatalf("after the merge the digests differ:\ncaller %+v\nserver %+v", got, want)
	}
	if got, want := all(t, p.caller.Store), all(t, p.server.Store); !reflect.DeepEqual(got, want) {
		t.Fatalf("after the merge the records differ:\ncaller %+v\nserver %+v", got, want)
	}
	for _, k := range []store.Key{secretKey("server-only"), secretKey("caller-only")} {
		current(t, p.caller.Store, k)
	}
	for _, c := range conflicts {
		if got := current(t, p.caller.Store, c.winner.Key); !reflect.DeepEqual(got, c.winner) {
			t.Errorf("at %s/%s the stores hold %+v, want the winner %+v", c.winner.Key.Kind, c.winner.Key.ID, got, c.winner)
		}
	}
	if got, want := p.calls.all(), []string{pbconnect.PeerServiceMergeProcedure, pbconnect.PeerServicePushRecordsProcedure}; !slices.Equal(got, want) {
		t.Errorf("MergeWith called %v, want %v", got, want)
	}
}

func TestMergeWithIsNoOpWhenEqual(t *testing.T) {
	p := newPair(t)
	putSecret(t, p.server, "a", "1")
	deleteRecord(t, p.server, secretKey("a"))
	putSecret(t, p.server, "b", "2")
	serverRecs, callerRecs := all(t, p.server.Store), all(t, p.caller.Store)
	if err := p.caller.Store.ApplyBatch(p.caller.Clock, serverRecs); err != nil {
		t.Fatal(err)
	}
	if err := p.server.Store.ApplyBatch(p.server.Clock, callerRecs); err != nil {
		t.Fatal(err)
	}
	before := digest(t, p.server.Store)
	if got := digest(t, p.caller.Store); !slices.Equal(got, before) {
		t.Fatalf("the fixture's stores differ:\ncaller %+v\nserver %+v", got, before)
	}

	if err := p.mergeWith(t); err != nil {
		t.Fatal(err)
	}

	for name, s := range map[string]*store.Store{"caller": p.caller.Store, "server": p.server.Store} {
		if got := digest(t, s); !slices.Equal(got, before) {
			t.Errorf("the merge changed the %s's store: %+v, want %+v", name, got, before)
		}
	}
	if got, want := p.calls.all(), []string{pbconnect.PeerServiceMergeProcedure}; !slices.Equal(got, want) {
		t.Errorf("MergeWith called %v, want only %v: there is nothing to push", got, want)
	}
}

func TestMergeWithFutureStampFails(t *testing.T) {
	p := newPair(t)
	putSecret(t, p.server, "valid", "v")
	p.server.wall.Advance(beyondDrift)
	future := putSecret(t, p.server, "skewed-write", "f")
	putSecret(t, p.caller, "own", "o")
	before, latest := all(t, p.caller.Store), p.caller.Clock.Latest()

	err := p.mergeWith(t)
	if !errors.Is(err, hlc.ErrFuture) {
		t.Fatalf("MergeWith = %v, want an error wrapping hlc.ErrFuture", err)
	}
	if !strings.Contains(err.Error(), "secret/system/skewed-write") {
		t.Errorf("error %q does not name the record", err)
	}
	wantUnchanged(t, "caller", p.caller.Store, before)
	if got := p.caller.Clock.Latest(); got != latest || got.Compare(future.Stamp) >= 0 {
		t.Errorf("the caller's clock moved to %+v, from %+v; the future stamp is %+v", got, latest, future.Stamp)
	}
	if got, want := p.calls.all(), []string{pbconnect.PeerServiceMergeProcedure}; !slices.Equal(got, want) {
		t.Errorf("MergeWith called %v, want only %v", got, want)
	}
}

func TestMergeWithPushRefusedAsTooFarAhead(t *testing.T) {
	p := newPair(t)
	p.caller.wall.Advance(beyondDrift)
	putSecret(t, p.caller, "skewed-write", "f")
	before := all(t, p.server.Store)

	err := p.mergeWith(t)
	wantCode(t, err, connect.CodeFailedPrecondition, "refused this node's records as too far ahead", "secret/system/skewed-write")
	wantUnchanged(t, "server", p.server.Store, before)
	if got, want := p.skewed.all(), []uuid.UUID{p.caller.ID}; !slices.Equal(got, want) {
		t.Errorf("markSkewed was called for %v, want %v", got, want)
	}
}

// Fetch returns every record the server holds, markers included, and changes
// neither store: it is the copy a node whose clock ran ahead takes in place
// of its own.
func TestFetchReturnsEveryRecordOfThePeer(t *testing.T) {
	p := newPair(t)
	putSecret(t, p.server, "a", "1")
	deleteRecord(t, p.server, secretKey("a"))
	putSecret(t, p.server, "b", "2")
	putSecret(t, p.caller, "caller-only", "c")
	callerBefore, serverBefore := all(t, p.caller.Store), all(t, p.server.Store)

	got, err := Fetch(t.Context(), p.caller.Store, p.server.ID, p.client)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, serverBefore) {
		t.Fatalf("Fetch = %+v, want every record of the server, %+v", got, serverBefore)
	}
	wantUnchanged(t, "caller", p.caller.Store, callerBefore)
	wantUnchanged(t, "server", p.server.Store, serverBefore)
	if got, want := p.calls.all(), []string{pbconnect.PeerServiceMergeProcedure}; !slices.Equal(got, want) {
		t.Errorf("Fetch called %v, want only %v", got, want)
	}
}

// Fetch takes records only from a peer that the caller's store records as a
// node it may replicate with, and calls nothing otherwise.
func TestFetchRefusesPeerThatMayNotReplicate(t *testing.T) {
	for name, set := range mayNotReplicate {
		t.Run(name, func(t *testing.T) {
			p := newPair(t)
			set(t, p)
			_, err := Fetch(t.Context(), p.caller.Store, p.server.ID, p.client)
			wantNotReplicator(t, p, err)
			if got := p.calls.all(); len(got) != 0 {
				t.Errorf("Fetch called %v, want no call", got)
			}
		})
	}
}

// mayNotReplicate are the ways the caller's store can record the server as a
// node it may not exchange store records with.
var mayNotReplicate = map[string]func(t *testing.T, p *pair){
	"with no node record": func(t *testing.T, p *pair) { deleteRecord(t, p.caller, nodeKey(p.server.ID)) },
	"pending": func(t *testing.T, p *pair) {
		putNode(t, p.caller, p.server.ID, pb.NodeState_NODE_STATE_PENDING, pb.Priority_PRIORITY_NORMAL)
	},
	"removed": func(t *testing.T, p *pair) {
		putNode(t, p.caller, p.server.ID, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL)
	},
	"a worker (NEVER)": func(t *testing.T, p *pair) {
		putNode(t, p.caller, p.server.ID, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NEVER)
	},
}

// wantNotReplicator fails the test unless err says that the server may not
// replicate, naming it.
func wantNotReplicator(t *testing.T, p *pair, err error) {
	t.Helper()
	if !errors.Is(err, records.ErrNotReplicator) || !strings.Contains(err.Error(), p.server.ID.String()) {
		t.Fatalf("err = %v, want records.ErrNotReplicator naming the server %s", err, p.server.ID)
	}
}

func TestMergeWithRefusesPeerThatMayNotReplicate(t *testing.T) {
	for name, set := range mayNotReplicate {
		t.Run(name, func(t *testing.T) {
			p := newPair(t)
			set(t, p)
			putSecret(t, p.caller, "caller-only", "c")
			putSecret(t, p.server, "server-only", "s")
			callerBefore, serverBefore := all(t, p.caller.Store), all(t, p.server.Store)

			wantNotReplicator(t, p, p.mergeWith(t))
			wantUnchanged(t, "caller", p.caller.Store, callerBefore)
			wantUnchanged(t, "server", p.server.Store, serverBefore)
			if got := p.calls.all(); len(got) != 0 {
				t.Errorf("MergeWith called %v, want no call", got)
			}
		})
	}
}

// afterMerge is a client that runs hook once a Merge response has arrived,
// before MergeWith sees it.
type afterMerge struct {
	pbconnect.PeerServiceClient
	hook func()
}

func (c afterMerge) Merge(ctx context.Context, req *pb.MergeRequest) (*pb.MergeResponse, error) {
	res, err := c.PeerServiceClient.Merge(ctx, req)
	c.hook()
	return res, err
}

func TestMergeWithRechecksPeer(t *testing.T) {
	t.Run("before applying the response", func(t *testing.T) {
		p := newPair(t)
		fromServer := putSecret(t, p.server, "server-only", "s")
		putSecret(t, p.caller, "caller-only", "c")
		serverBefore := all(t, p.server.Store)
		removeServer := func() {
			putNode(t, p.caller, p.server.ID, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL)
		}

		wantNotReplicator(t, p, p.mergeVia(t, afterMerge{PeerServiceClient: p.client, hook: removeServer}))
		if holds(t, p.caller.Store, fromServer) {
			t.Error("the caller applied the response of a peer it no longer replicates with")
		}
		wantUnchanged(t, "server", p.server.Store, serverBefore)
		if got, want := p.calls.all(), []string{pbconnect.PeerServiceMergeProcedure}; !slices.Equal(got, want) {
			t.Errorf("MergeWith called %v, want only %v", got, want)
		}
	})
	t.Run("before pushing", func(t *testing.T) {
		// The server's own records say it was removed. Once the caller has
		// applied them, it must push nothing to the server.
		p := newPair(t)
		removed := putNode(t, p.server, p.server.ID, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL)
		putSecret(t, p.caller, "caller-only", "c")
		serverBefore := all(t, p.server.Store)

		wantNotReplicator(t, p, p.mergeWith(t))
		if !holds(t, p.caller.Store, removed) {
			t.Error("the caller did not apply the response")
		}
		wantUnchanged(t, "server", p.server.Store, serverBefore)
		if got, want := p.calls.all(), []string{pbconnect.PeerServiceMergeProcedure}; !slices.Equal(got, want) {
			t.Errorf("MergeWith called %v, want only %v", got, want)
		}
	})
}

func TestPushRecordsFutureStampRejectsBatch(t *testing.T) {
	p := newPair(t)
	first := putSecret(t, p.caller, "first", "1")
	future := store.Record{
		Key:   secretKey("skewed-write"),
		Value: secretValue(t, "skewed-write", "f"),
		Stamp: hlc.Stamp{Wall: start.Add(beyondDrift).UnixMilli(), Node: p.caller.ID},
	}
	last := putSecret(t, p.caller, "last", "2")
	before, latest := all(t, p.server.Store), p.server.Clock.Latest()

	err := p.push(t, first, future, last)
	wantCode(t, err, connect.CodeFailedPrecondition, "secret/system/skewed-write", p.caller.ID.String())
	wantUnchanged(t, "server", p.server.Store, before)
	if got := p.server.Clock.Latest(); got != latest {
		t.Errorf("the server's clock moved to %+v, from %+v", got, latest)
	}
	if got, want := p.skewed.all(), []uuid.UUID{p.caller.ID}; !slices.Equal(got, want) {
		t.Errorf("markSkewed was called for %v, want %v", got, want)
	}
}

// refusedAsSticky reports whether err refuses r for its stickiness.
func refusedAsSticky(err error, r store.Record) bool {
	return err != nil && strings.Contains(err.Error(), r.Key.ID) && strings.Contains(err.Error(), "sticky")
}

func TestStickyMustBeRemovedNode(t *testing.T) {
	stamped := func(p *pair, r store.Record) store.Record {
		r.Stamp = p.caller.Clock.Now()
		return r
	}
	other := uuid.New()
	bad := map[string]store.Record{
		"a sticky secret": {
			Key: secretKey("sticky"), Value: secretValue(t, "sticky", "v"), Sticky: true,
		},
		"a REMOVED node record that is not sticky": {
			Key: nodeKey(other), Value: encode(t, recordstest.Node(t, other, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL)),
		},
	}
	for name, r := range bad {
		t.Run("PushRecords refuses "+name, func(t *testing.T) {
			p := newPair(t)
			valid := putSecret(t, p.caller, "valid", "v")
			before := all(t, p.server.Store)

			err := p.push(t, valid, stamped(p, r))
			wantCode(t, err, connect.CodeInvalidArgument, r.Key.ID, "sticky")
			wantUnchanged(t, "server", p.server.Store, before)
			if got := p.skewed.all(); len(got) != 0 {
				t.Errorf("markSkewed was called for %v, want no call", got)
			}
		})
		t.Run("MergeWith refuses "+name, func(t *testing.T) {
			p := newPair(t)
			putSecret(t, p.server, "valid", "v")
			if err := p.server.Store.ApplyBatch(p.server.Clock, []store.Record{stamped(p, r)}); err != nil {
				t.Fatal(err)
			}
			before := all(t, p.caller.Store)

			if err := p.mergeWith(t); !refusedAsSticky(err, r) {
				t.Fatalf("MergeWith = %v, want an error naming %s and its stickiness", err, r.Key.ID)
			}
			wantUnchanged(t, "caller", p.caller.Store, before)
		})
		t.Run("Follow refuses "+name, func(t *testing.T) {
			p := newPair(t)
			if err := p.server.Store.ApplyBatch(p.server.Clock, []store.Record{stamped(p, r)}); err != nil {
				t.Fatal(err)
			}
			before := all(t, p.caller.Store)

			if err := p.follow(t).wait(t); !refusedAsSticky(err, r) {
				t.Fatalf("Follow = %v, want an error naming %s and its stickiness", err, r.Key.ID)
			}
			wantUnchanged(t, "caller", p.caller.Store, before)
		})
	}
}

// refusedFor reports whether err refuses r for its content, saying word.
func refusedFor(err error, r store.Record, word string) bool {
	return err != nil && strings.Contains(err.Error(), r.Key.ID) && strings.Contains(err.Error(), word)
}

// Every record received is checked by records.Check, and one bad record
// refuses its whole batch.
func TestRecordContentIsCheckedAtIntake(t *testing.T) {
	other := uuid.New()
	noKeys := &pb.NodeRecord{Id: other.String(), Name: "other", State: pb.NodeState_NODE_STATE_APPROVED, Priority: pb.Priority_PRIORITY_NORMAL}
	badWrapKey := recordstest.Node(t, other, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
	badWrapKey.WrapPublicKey = []byte("not a key")
	setting := func(name string) store.Key { return store.Key{Kind: store.KindSetting, ID: name} }
	wrap := func(id string) store.Key { return store.Key{Kind: store.KindKeyWrap, ID: id} }
	for name, tc := range map[string]struct {
		key   store.Key
		value proto.Message
		word  string // the refusal must say it
	}{
		"a node record with no priority":                            {nodeKey(other), recordstest.Node(t, other, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_UNSPECIFIED), "invalid priority"},
		"an approved node record with no keys":                      {nodeKey(other), noKeys, "cert_public_key"},
		"an approved node record whose wrapping key does not parse": {nodeKey(other), badWrapKey, "wrap_public_key: it does not parse"},
		"a setting no one defines": {
			setting("colour"), &pb.SettingRecord{Name: "colour", Value: "blue"}, "not a setting of the cluster",
		},
		"a probation of 0 seconds": {
			setting(records.SettingProbationSeconds), &pb.SettingRecord{Name: records.SettingProbationSeconds, Value: "0"}, records.SettingProbationSeconds,
		},
		"a key wrap stored under another node's ID": {
			wrap(records.KeyWrapID(dataKeyID, uuid.New())), &pb.KeyWrapRecord{DataKeyId: dataKeyID, NodeId: other.String(), Wrapped: []byte("w")}, "key-wrap ID",
		},
		"a key wrap of a malformed data key": {
			wrap("k/" + other.String()), &pb.KeyWrapRecord{DataKeyId: "k", NodeId: other.String(), Wrapped: []byte("w")}, "data key ID",
		},
		"a secret under a malformed data key": {
			secretKey("s"), secretUnder("s", "x", "k"), "data key ID",
		},
	} {
		bad := func(p *pair) store.Record {
			return store.Record{Key: tc.key, Value: encode(t, tc.value), Stamp: p.caller.Clock.Now()}
		}
		t.Run("PushRecords refuses "+name, func(t *testing.T) {
			p := newPair(t)
			valid := putSecret(t, p.caller, "valid", "v")
			before := all(t, p.server.Store)

			r := bad(p)
			err := p.push(t, valid, r)
			wantCode(t, err, connect.CodeInvalidArgument, r.Key.ID, tc.word)
			wantUnchanged(t, "server", p.server.Store, before)
		})
		t.Run("MergeWith refuses "+name, func(t *testing.T) {
			p := newPair(t)
			putSecret(t, p.server, "valid", "v")
			r := bad(p)
			if err := p.server.Store.ApplyBatch(p.server.Clock, []store.Record{r}); err != nil {
				t.Fatal(err)
			}
			before := all(t, p.caller.Store)

			if err := p.mergeWith(t); !refusedFor(err, r, tc.word) {
				t.Fatalf("MergeWith = %v, want an error naming %s and saying %q", err, r.Key.ID, tc.word)
			}
			wantUnchanged(t, "caller", p.caller.Store, before)
		})
		t.Run("Follow refuses "+name, func(t *testing.T) {
			p := newPair(t)
			r := bad(p)
			if err := p.server.Store.ApplyBatch(p.server.Clock, []store.Record{r}); err != nil {
				t.Fatal(err)
			}
			before := all(t, p.caller.Store)

			if err := p.follow(t).wait(t); !refusedFor(err, r, tc.word) {
				t.Fatalf("Follow = %v, want an error naming %s and saying %q", err, r.Key.ID, tc.word)
			}
			wantUnchanged(t, "caller", p.caller.Store, before)
		})
	}
}

func TestFollowAppliesLeaderWrites(t *testing.T) {
	p := newPair(t)
	before := putSecret(t, p.server, "before", "1")

	f := p.follow(t)
	waitUntilHolds(t, p.caller.Store, before)
	during := putSecret(t, p.server, "during", "2")
	deleted := deleteRecord(t, p.server, before.Key)
	waitUntilHolds(t, p.caller.Store, during, deleted)

	if leader := all(t, p.server.Store); !holds(t, p.caller.Store, leader...) {
		t.Errorf("the follower holds %+v, want every record of the leader's %+v", all(t, p.caller.Store), leader)
	}
	f.cancel()
	if err := f.wait(t); err != nil {
		t.Fatalf("Follow = %v once its context was canceled, want nil", err)
	}
}

func TestFollowFutureStampFails(t *testing.T) {
	t.Run("in the catch-up batch, which is applied not at all", func(t *testing.T) {
		p := newPair(t)
		putSecret(t, p.server, "valid", "v")
		p.server.wall.Advance(beyondDrift)
		putSecret(t, p.server, "skewed-write", "f")
		before := all(t, p.caller.Store)

		err := p.follow(t).wait(t)
		if !errors.Is(err, hlc.ErrFuture) || !strings.Contains(err.Error(), "secret/system/skewed-write") {
			t.Fatalf("Follow = %v, want an error wrapping hlc.ErrFuture naming the record", err)
		}
		wantUnchanged(t, "follower", p.caller.Store, before)
	})
	t.Run("on the live stream, after which earlier records stay", func(t *testing.T) {
		p := newPair(t)
		f := p.follow(t)
		first := putSecret(t, p.server, "first", "1")
		waitUntilHolds(t, p.caller.Store, first)
		latest := p.caller.Clock.Latest()

		p.server.wall.Advance(beyondDrift)
		future := putSecret(t, p.server, "skewed-write", "f")

		err := f.wait(t)
		if !errors.Is(err, hlc.ErrFuture) || !strings.Contains(err.Error(), "secret/system/skewed-write") {
			t.Fatalf("Follow = %v, want an error wrapping hlc.ErrFuture naming the record", err)
		}
		if !holds(t, p.caller.Store, first) || holds(t, p.caller.Store, future) {
			t.Errorf("the follower holds %+v; want the first record and not the future one", all(t, p.caller.Store))
		}
		if got := p.caller.Clock.Latest(); got != latest {
			t.Errorf("the follower's clock moved to %+v, from %+v", got, latest)
		}
	})
}

func TestFollowRefusesLeaderThatMayNotReplicate(t *testing.T) {
	for name, set := range mayNotReplicate {
		t.Run(name, func(t *testing.T) {
			p := newPair(t)
			set(t, p)
			putSecret(t, p.server, "server-only", "s")
			before := all(t, p.caller.Store)

			wantNotReplicator(t, p, p.follow(t).wait(t))
			wantUnchanged(t, "caller", p.caller.Store, before)
			if got := p.calls.all(); len(got) != 0 {
				t.Errorf("Follow called %v, want no call", got)
			}
		})
	}
}

func TestFollowEndsWhenLeaderRemovedLocally(t *testing.T) {
	p := newPair(t)
	f := p.follow(t)
	first := putSecret(t, p.server, "first", "1")
	waitUntilHolds(t, p.caller.Store, first)

	putNode(t, p.caller, p.server.ID, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL)
	second := putSecret(t, p.server, "second", "2")

	wantNotReplicator(t, p, f.wait(t))
	if holds(t, p.caller.Store, second) {
		t.Error("the follower applied a record from a leader its store records as removed")
	}
}

func TestReplicateRefusedWhenNotLeader(t *testing.T) {
	p := newPair(t)
	p.leading.Store(false)
	putSecret(t, p.server, "s", "v")
	before := all(t, p.caller.Store)

	wantCode(t, p.follow(t).wait(t), connect.CodeFailedPrecondition, "not the leader")
	wantUnchanged(t, "caller", p.caller.Store, before)
}

func TestReplicateHasNoGap(t *testing.T) {
	type written struct {
		r   store.Record
		err error
	}
	inGap := make(chan written, 1)
	p := newPair(t, func(p *pair) {
		var once sync.Once
		p.sv.betweenSubscribeAndCatchUp = func() {
			once.Do(func() {
				r, err := p.server.Store.Put(p.server.Clock, secretKey("in-the-gap"), secretValue(t, "in-the-gap", "v"), false)
				inGap <- written{r, err}
			})
		}
	})

	p.follow(t)
	var w written
	select {
	case w = <-inGap:
	case <-time.After(patience):
		t.Fatal("gave up waiting for the server to subscribe")
	}
	if w.err != nil {
		t.Fatal(w.err)
	}
	waitUntilHolds(t, p.caller.Store, w.r)
}

func TestReplicateEndsWhenLeadershipLost(t *testing.T) {
	p := newPair(t)
	f := p.follow(t)
	first := putSecret(t, p.server, "first", "1")
	waitUntilHolds(t, p.caller.Store, first)

	p.leading.Store(false)
	second := putSecret(t, p.server, "second", "2")

	wantCode(t, f.wait(t), connect.CodeFailedPrecondition, "not the leader")
	if holds(t, p.caller.Store, second) {
		t.Error("the follower received a record sent after the server stopped leading")
	}
}

func TestReplicateEndsWhenFollowerRemoved(t *testing.T) {
	for name, change := range map[string]struct {
		state    pb.NodeState
		priority pb.Priority
	}{
		"removed":       {pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL},
		"made a worker": {pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NEVER},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPair(t)
			f := p.follow(t)
			first := putSecret(t, p.server, "first", "1")
			waitUntilHolds(t, p.caller.Store, first)

			changed := putNode(t, p.server, p.caller.ID, change.state, change.priority)
			if change.state == pb.NodeState_NODE_STATE_REMOVED {
				p.cluster.Remove(p.caller.Node) // as the daemon's member list would
			}
			later := putSecret(t, p.server, "later", "2")

			wantCode(t, f.wait(t), connect.CodePermissionDenied, p.caller.ID.String())
			if holds(t, p.caller.Store, changed) || holds(t, p.caller.Store, later) {
				t.Errorf("the follower received records after its node record changed: %+v", all(t, p.caller.Store))
			}
		})
	}
}

func TestReplicateEndsWhenStoreCloses(t *testing.T) {
	t.Run("while it waits for a record", func(t *testing.T) {
		p := newPair(t)
		f := p.follow(t)
		first := putSecret(t, p.server, "first", "1")
		waitUntilHolds(t, p.caller.Store, first)

		closeStore(t, p.server)
		wantCode(t, f.wait(t), connect.CodeUnavailable, "closed")
	})
	t.Run("after it took a record from the subscription", func(t *testing.T) {
		// The store closes between Replicate taking a record and sending it,
		// so the checks before the send read a closed store. send is called
		// directly to make that order certain; the stream is never reached.
		p := newPair(t)
		r := putSecret(t, p.server, "taken", "1")
		closeStore(t, p.server)

		err := p.sv.send(p.caller.ID, pbconnect.PeerServiceReplicateServerStream{}, []store.Record{r})
		wantCode(t, err, connect.CodeUnavailable, "closed")
	})
}

func TestCallsOnClosedStoreAreUnavailable(t *testing.T) {
	for name, call := range map[string]func(t *testing.T, p *pair) error{
		"Merge":       func(t *testing.T, p *pair) error { return p.mergeWith(t) },
		"PushRecords": func(t *testing.T, p *pair) error { return p.push(t, putSecret(t, p.caller, "pushed", "v")) },
		"Replicate":   func(t *testing.T, p *pair) error { return p.follow(t).wait(t) },
	} {
		t.Run(name, func(t *testing.T) {
			p := newPair(t)
			closeStore(t, p.server)
			wantCode(t, call(t, p), connect.CodeUnavailable, "closed")
		})
	}
}

// closeStore closes n's store, as a daemon does when it stops.
func closeStore(t *testing.T, n testNode) {
	t.Helper()
	if err := n.Store.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerCannotReplicate(t *testing.T) {
	p := newPair(t)
	putNode(t, p.server, p.caller.ID, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NEVER)
	putSecret(t, p.server, "held-by-the-server", "v")
	serverBefore := all(t, p.server.Store)

	t.Run("Merge", func(t *testing.T) {
		before := all(t, p.caller.Store)
		wantCode(t, p.mergeWith(t), connect.CodePermissionDenied, p.caller.ID.String(), "NEVER")
		wantUnchanged(t, "worker", p.caller.Store, before)
	})
	t.Run("PushRecords", func(t *testing.T) {
		wantCode(t, p.push(t, putSecret(t, p.caller, "pushed", "v")), connect.CodePermissionDenied, p.caller.ID.String(), "NEVER")
		wantUnchanged(t, "server", p.server.Store, serverBefore)
	})
	t.Run("Replicate", func(t *testing.T) {
		before := all(t, p.caller.Store)
		wantCode(t, p.follow(t).wait(t), connect.CodePermissionDenied, p.caller.ID.String(), "NEVER")
		wantUnchanged(t, "worker", p.caller.Store, before)
	})
}

func TestCallerMustBeApprovedMember(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(t *testing.T, p *pair) // makes the server's record of the caller what the case says
		code connect.Code
		word string // the error must contain it
	}{
		"with no node record": {
			set:  func(t *testing.T, p *pair) { deleteRecord(t, p.server, nodeKey(p.caller.ID)) },
			code: connect.CodePermissionDenied,
			word: "no node record",
		},
		"pending": {
			set: func(t *testing.T, p *pair) {
				putNode(t, p.server, p.caller.ID, pb.NodeState_NODE_STATE_PENDING, pb.Priority_PRIORITY_NORMAL)
			},
			code: connect.CodePermissionDenied,
			word: "PENDING",
		},
		"removed": {
			set: func(t *testing.T, p *pair) {
				putNode(t, p.server, p.caller.ID, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL)
			},
			code: connect.CodePermissionDenied,
			word: "REMOVED",
		},
		// A record with no valid priority is malformed: the responder's own
		// store is at fault, not the caller.
		"approved with no priority": {
			set: func(t *testing.T, p *pair) {
				putNode(t, p.server, p.caller.ID, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_UNSPECIFIED)
			},
			code: connect.CodeInternal,
			word: "invalid priority",
		},
	} {
		t.Run(name, func(t *testing.T) {
			for call, run := range map[string]func(t *testing.T, p *pair, pushed store.Record) error{
				"Merge":       func(t *testing.T, p *pair, _ store.Record) error { return p.mergeWith(t) },
				"PushRecords": func(t *testing.T, p *pair, pushed store.Record) error { return p.push(t, pushed) },
				"Replicate":   func(t *testing.T, p *pair, _ store.Record) error { return p.follow(t).wait(t) },
			} {
				t.Run(call, func(t *testing.T) {
					p := newPair(t)
					tc.set(t, p)
					pushed := putSecret(t, p.caller, "pushed", "v")
					putSecret(t, p.server, "held-by-the-server", "v")
					callerBefore, serverBefore := all(t, p.caller.Store), all(t, p.server.Store)

					wantCode(t, run(t, p, pushed), tc.code, p.caller.ID.String(), tc.word)
					wantUnchanged(t, "caller", p.caller.Store, callerBefore)
					wantUnchanged(t, "server", p.server.Store, serverBefore)
				})
			}
		})
	}
}

func TestServerOutsideRequireNodeIsInternalError(t *testing.T) {
	p := newPair(t)
	ctx := t.Context() // no calling node: the call did not pass RequireNode
	_, err := p.sv.Merge(ctx, &pb.MergeRequest{})
	wantCode(t, err, connect.CodeInternal, "RequireNode")
	_, err = p.sv.PushRecords(ctx, &pb.PushRecordsRequest{})
	wantCode(t, err, connect.CodeInternal, "RequireNode")
	err = p.sv.Replicate(ctx, &pb.ReplicateRequest{}, pbconnect.PeerServiceReplicateServerStream{})
	wantCode(t, err, connect.CodeInternal, "RequireNode")
}

func TestFromProto(t *testing.T) {
	node := uuid.New()
	stamp := hlc.Stamp{Wall: start.UnixMilli(), Counter: 7, Node: node}
	valid := map[string]store.Record{
		"a secret":          {Key: secretKey("s"), Value: secretValue(t, "s", "v"), Stamp: stamp},
		"a deletion marker": {Key: secretKey("s"), Stamp: stamp, Deleted: true},
		"a sticky removal":  {Key: nodeKey(node), Value: encode(t, recordstest.Node(t, node, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL)), Stamp: stamp, Sticky: true},
		"an approved node":  {Key: nodeKey(node), Value: encode(t, recordstest.Node(t, node, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)), Stamp: stamp},
	}
	for name, r := range valid {
		t.Run("keeps "+name, func(t *testing.T) {
			got, err := FromProto(ToProto(r))
			if err != nil || !reflect.DeepEqual(got, r) {
				t.Fatalf("FromProto(ToProto(%+v)) = %+v, %v", r, got, err)
			}
		})
	}

	aSecret := func(change func(m *pb.Record)) *pb.Record {
		m := ToProto(store.Record{Key: secretKey("s"), Value: secretValue(t, "s", "v"), Stamp: stamp})
		change(m)
		return m
	}
	for name, tc := range map[string]struct {
		m    *pb.Record
		word string // the error must contain it
	}{
		"an unknown kind":               {aSecret(func(m *pb.Record) { m.Kind = "widget" }), `"widget"`},
		"an empty id":                   {aSecret(func(m *pb.Record) { m.Id = "" }), "empty id"},
		"no stamp":                      {aSecret(func(m *pb.Record) { m.Stamp = nil }), "no stamp"},
		"the zero stamp":                {aSecret(func(m *pb.Record) { m.Stamp = ToProto(store.Record{}).GetStamp() }), "zero stamp"},
		"a stamp with the nil node":     {aSecret(func(m *pb.Record) { m.Stamp.Node = uuid.Nil[:] }), "nil UUID"},
		"a stamp node of 15 bytes":      {aSecret(func(m *pb.Record) { m.Stamp.Node = node[:15] }), "stamp node"},
		"a deleted record with a value": {aSecret(func(m *pb.Record) { m.Deleted = true }), "deleted"},
		"a sticky secret":               {aSecret(func(m *pb.Record) { m.Sticky = true }), "sticky"},
		"a secret under a malformed data key": {
			aSecret(func(m *pb.Record) {
				m.Value = encode(t, secretUnder("s", "x", "k"))
			}),
			"data key ID",
		},
		"a REMOVED node that is not sticky": {
			ToProto(store.Record{Key: nodeKey(node), Value: encode(t, recordstest.Node(t, node, pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL)), Stamp: stamp}),
			"not sticky",
		},
		"a node with no priority": {
			ToProto(store.Record{Key: nodeKey(node), Value: encode(t, recordstest.Node(t, node, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_UNSPECIFIED)), Stamp: stamp}),
			"invalid priority",
		},
		"an approved node with no certificate key": {
			ToProto(store.Record{Key: nodeKey(node), Value: encode(t, &pb.NodeRecord{Id: node.String(), Name: "node", State: pb.NodeState_NODE_STATE_APPROVED, Priority: pb.Priority_PRIORITY_NORMAL}), Stamp: stamp}),
			"cert_public_key",
		},
		"an empty live token": {
			ToProto(store.Record{Key: store.Key{Kind: store.KindToken, ID: "t"}, Stamp: stamp}),
			`token record "t"`,
		},
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			if got, err := FromProto(tc.m); err == nil || !strings.Contains(err.Error(), tc.word) {
				t.Fatalf("FromProto = %+v, %v; want an error containing %q", got, err, tc.word)
			}
		})
	}
}
