package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records/recordstest"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// firstAddr is the first node's last known address, as a worker's
// members.json holds it.
const firstAddr = "first.test:7443"

// joinedList is the member list of a worker of first's cluster as it joined:
// first, at firstAddr, and the worker itself.
func joinedList(t *testing.T, first *Core, worker *nodefiles.Identity) []nodefiles.Member {
	t.Helper()
	firstKeys, err := first.id.PublicKeys()
	if err != nil {
		t.Fatal(err)
	}
	workerKeys, err := worker.PublicKeys()
	if err != nil {
		t.Fatal(err)
	}
	return []nodefiles.Member{
		{ID: first.ID(), CertPublicKey: firstKeys.Cert, State: pb.NodeState_NODE_STATE_APPROVED, Priority: pb.Priority_PRIORITY_NORMAL},
		{ID: worker.ID, CertPublicKey: workerKeys.Cert, State: pb.NodeState_NODE_STATE_APPROVED, Priority: pb.Priority_PRIORITY_NEVER},
	}
}

// workerFiles writes, in a directory of its own, the files of a worker that
// first, a cluster's first node, approves with priority NEVER: its identity
// and priority, the certificates first issues it, and as its member list
// what list returns. It returns the directory.
func workerFiles(t *testing.T, first *Core, list func(worker *nodefiles.Identity) []nodefiles.Member) string {
	t.Helper()
	id, err := nodefiles.NewIdentity("worker")
	if err != nil {
		t.Fatal(err)
	}
	putNode(t, first, recordstest.NodeOf(t, id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NEVER))
	certs, err := first.IssueCerts(id.ID, "node")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := nodefiles.SaveIdentity(dir, id); err != nil {
		t.Fatal(err)
	}
	if err := nodefiles.SavePriority(dir, pb.Priority_PRIORITY_NEVER); err != nil {
		t.Fatal(err)
	}
	if err := nodefiles.SaveCerts(dir, certs); err != nil {
		t.Fatal(err)
	}
	if err := nodefiles.SaveMembers(dir, list(id)); err != nil {
		t.Fatal(err)
	}
	// What the join saves: the address of the member it joined through.
	if err := nodefiles.SavePeers(dir, []nodefiles.Peer{{ID: first.ID(), Addr: firstAddr}}); err != nil {
		t.Fatal(err)
	}
	return dir
}

// newWorker returns a worker of first's cluster, as it joined (joinedList),
// closed when the test ends, and its directory.
func newWorker(t *testing.T, first *Core, c clock.Clock) (*Core, string) {
	t.Helper()
	dir := workerFiles(t, first, func(w *nodefiles.Identity) []nodefiles.Member { return joinedList(t, first, w) })
	return newCore(t, dir, c), dir
}

// A member with no store is a worker: it starts from members.json, which
// gives it its member view, and peers.json, the last known address of each
// peer, and it is never eligible.
func TestWorkerStartsFromItsMemberList(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	worker, _ := newWorker(t, first, fake)

	if want := []membership.PeerAddr{{ID: first.ID(), Addr: firstAddr}}; !reflect.DeepEqual(worker.Table().KnownAddrs(), want) {
		t.Errorf("the worker's table knows %v, want %v", worker.Table().KnownAddrs(), want)
	}
	if p, ok := worker.view.member(first.ID()); !ok || p != pb.Priority_PRIORITY_NORMAL {
		t.Errorf("the worker's view records the first node as %v, %v; want an approved member at NORMAL", p, ok)
	}
	if worker.OwnRecordMissing() || worker.Ranked() || worker.status().Eligible {
		t.Errorf("the worker: own record missing %v, ranked %v, eligible %v; want all false",
			worker.OwnRecordMissing(), worker.Ranked(), worker.status().Eligible)
	}
}

// A worker's member list may hold a REMOVED member whose record removal
// trimmed, with no name and no priority (spec §5.5): the worker starts from it,
// and its peer checks refuse that member as removed.
func TestWorkerStartsWithATrimmedRemovedMember(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	gone := recordstest.Node(t, uuid.New(), pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
	goneID := uuid.MustParse(gone.GetId())
	dir := workerFiles(t, first, func(w *nodefiles.Identity) []nodefiles.Member {
		return append(joinedList(t, first, w), nodefiles.Member{ID: goneID, CertPublicKey: gone.GetCertPublicKey(), State: pb.NodeState_NODE_STATE_REMOVED})
	})
	worker := newCore(t, dir, fake)
	if got := worker.view.lookup(goneID); !reflect.DeepEqual(got, ca.Removed()) {
		t.Errorf("the worker's peer checks see the removed member as %+v, want it removed", got)
	}
}

// A worker holds no store, and no wrap of a data key: Store panics, naming
// what was asked, and WithStore lends neither.
func TestWorkerRefusesWhatNeedsAStore(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	worker, _ := newWorker(t, first, fake)
	err := worker.WithStore(func(*store.Store, *secrets.Keyring) error {
		t.Error("WithStore on a worker lends a store")
		return nil
	})
	if !errors.Is(err, ErrNoStore) {
		t.Errorf("WithStore on a worker = %v, want ErrNoStore", err)
	}
	defer func() {
		if msg := fmt.Sprint(recover()); !strings.Contains(msg, "Store on a worker") {
			t.Errorf("Store on a worker panics with %q, want a panic naming it", msg)
		}
	}()
	worker.Store()
}

// A member with no store and no members.json is refused: as a worker, its
// member list is members.json.
func TestNewCoreRefusesAWorkerWithoutItsMemberList(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	_, dir := newWorker(t, first, fake)
	if err := os.Remove(nodefiles.MembersPath(dir)); err != nil {
		t.Fatal(err)
	}
	if err := refusedCore(t, dir, fake); !strings.Contains(err.Error(), "members.json") || !strings.Contains(err.Error(), "worker") {
		t.Fatalf("NewCore = %v, want an error naming members.json", err)
	}
}

// A worker whose members.json holds a list it cannot run with is refused,
// with an error naming the file and what is wrong.
func TestNewCoreRefusesAWorkerWithABadMemberList(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	for _, tc := range []struct {
		name   string
		change func(list []nodefiles.Member) []nodefiles.Member // list is first's entry, then the worker's
		says   string
	}{
		{"no entry for the worker", func(list []nodefiles.Member) []nodefiles.Member { return list[:1] }, "no entry for this node"},
		{"a member twice", func(list []nodefiles.Member) []nodefiles.Member { return append(list, list[0]) }, "is in it twice"},
		{"the nil UUID", func(list []nodefiles.Member) []nodefiles.Member {
			return append(list, nodefiles.Member{State: pb.NodeState_NODE_STATE_APPROVED, Priority: pb.Priority_PRIORITY_NORMAL})
		}, "the nil UUID"},
		{"a PENDING member", func(list []nodefiles.Member) []nodefiles.Member {
			list[0].State = pb.NodeState_NODE_STATE_PENDING
			return list
		}, "only APPROVED and REMOVED members belong"},
		{"an invalid priority", func(list []nodefiles.Member) []nodefiles.Member {
			list[0].Priority = pb.Priority(99)
			return list
		}, "priority"},
		{"an approved member whose certificate key does not parse", func(list []nodefiles.Member) []nodefiles.Member {
			list[0].CertPublicKey = []byte("not a key")
			return list
		}, "cert_public_key: it does not parse"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := workerFiles(t, first, func(w *nodefiles.Identity) []nodefiles.Member { return tc.change(joinedList(t, first, w)) })
			err := refusedCore(t, dir, fake)
			if !strings.Contains(err.Error(), "members.json") || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("NewCore = %v, want an error naming members.json and saying %q", err, tc.says)
			}
		})
	}
}

// A member saves the addresses its table knows in peers.json, and saves them
// again when the table learns a new one.
func TestMemberSavesPeerAddresses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		first, _ := bootstrapped(t, fake)
		worker, dir := newWorker(t, first, fake)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- worker.savePeers(ctx) }()

		other := recordstest.Node(t, uuid.New(), pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_AVOID)
		otherID := uuid.MustParse(other.GetId())
		list, err := nodefiles.LoadMembers(dir)
		if err != nil {
			t.Fatal(err)
		}
		list = append(list, nodefiles.Member{ID: otherID, CertPublicKey: other.GetCertPublicKey(), State: pb.NodeState_NODE_STATE_APPROVED, Priority: pb.Priority_PRIORITY_AVOID})
		if err := worker.takeMembers(join.MemberList{Members: list}); err != nil {
			t.Fatal(err)
		}
		const otherAddr = "other.test:7443"
		if err := worker.Table().Hint(membership.PeerAddr{ID: otherID, Addr: otherAddr}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		got, err := nodefiles.LoadPeers(dir)
		if err != nil {
			t.Fatal(err)
		}
		want := map[uuid.UUID]string{first.ID(): firstAddr, otherID: otherAddr}
		if len(got) != len(want) {
			t.Fatalf("peers.json holds %v, want %v", got, want)
		}
		for _, p := range got {
			if want[p.ID] != p.Addr {
				t.Fatalf("peers.json holds %v, want %v", got, want)
			}
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("savePeers returned %v, want nil once its context ends", err)
		}
	})
}

// A worker that the node whose member list it follows refuses as removed
// stops: followMembers ends with the refusal (transport.ErrRemoved), as
// renewCerts does, whatever the heartbeat runner does. Here no heartbeat
// runner runs at all.
func TestFollowMembersStopsAWorkerRefusedAsRemoved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		first, _ := bootstrapped(t, fake)
		dir := workerFiles(t, first, func(w *nodefiles.Identity) []nodefiles.Member { return joinedList(t, first, w) })
		peer := servedPort(t, first, fake, func(uuid.UUID) ca.Membership { return ca.Removed() }, http.NotFoundHandler())
		cfg := testConfig(dir, fake)
		cfg.Dialer = peer
		worker, err := NewCore(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(worker.client.CloseIdleConnections)
		worker.Table().Observe(membership.Heartbeat{From: first.ID(), Report: membership.Report{Tier: 2, Eligible: true}, Wall: fake.Now()})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- worker.followMembers(ctx) }()
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, transport.ErrRemoved) {
				t.Fatalf("followMembers = %v, want transport.ErrRemoved", err)
			}
		default:
			cancel()
			<-done
			t.Fatal("followMembers runs on after the node it follows refused this worker as removed")
		}
	})
}

// A worker's run that follows a peer's member list, whose context ends, as
// the node's does when it stops or its role changes, has not ended on its
// own: followMembers, whose own context ends too, cannot take the end for
// the stream's, and rest, whichever of the two its select picks.
func TestMembersRunEndedByItsContextIsNoEndOfItsOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := clock.NewFake(start)
		first, _ := bootstrapped(t, fake)
		dir := workerFiles(t, first, func(w *nodefiles.Identity) []nodefiles.Member { return joinedList(t, first, w) })
		cfg := testConfig(dir, fake)
		cfg.Dialer = &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})} // nothing answers: the stream lasts until its context ends
		worker, err := NewCore(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(worker.client.CloseIdleConnections)

		ctx, cancel := context.WithCancel(t.Context())
		r := worker.followMembersOf(ctx, first.ID(), firstAddr, failurelog.New[uuid.UUID](cfg.Log, slog.LevelWarn, "peer"))
		cancel()
		synctest.Wait() // the run has returned
		select {
		case <-r.stoppedOnItsOwn():
			t.Errorf("the run's channel of its own end is ready once its context ended, with the error %v: followMembers would take the end for the stream's, and rest", r.err)
		default:
		}
		r.stop()
	})
}

// servedPort serves h, until the test ends, on first's port, with first's
// certificates, behind the node check (transport.RequireNode), which passes
// the callers that lookup gives as members; and returns the Dialer that
// reaches it, whatever address is dialed.
func servedPort(t *testing.T, first *Core, c clock.Clock, lookup ca.MemberLookup, h http.Handler) *pipeListener {
	t.Helper()
	caPEM, _ := first.CACertificates()
	chain, verify, err := verifiers(caPEM, lookup, c.Now)
	if err != nil {
		t.Fatal(err)
	}
	ln := &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
	srv := &http.Server{
		Handler:   transport.RequireNode(verify, false, h),
		TLSConfig: transport.ServerTLS(first.nodeCertificate, first.webCertificate, chain, slog.New(slog.DiscardHandler), c),
		ErrorLog:  slog.NewLogLogger(slog.DiscardHandler, slog.LevelWarn),
	}
	served := make(chan error, 1)
	go func() { served <- srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("the server ended with %v", err)
		}
	})
	return ln
}

// pipeListener is a net.Listener whose connections are the far ends of the
// pipes that its DialContext makes: a network of one listener.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *pipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }
