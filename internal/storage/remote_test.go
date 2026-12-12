package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/hanwen/go-fuse/v2/fuse"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/transport"
)

// remoteTest is node a holding the serverTest's record, its folder for /data
// made, as a's storage-client holds it, until stop.
type remoteTest struct {
	*serverTest
	remote *remote
	lines  *logtest.Lines
	stop   func()
}

func newRemoteTest(t *testing.T, withQUIC bool) *remoteTest {
	t.Helper()
	return newRemoteTestVia(t, withQUIC, &net.Dialer{}, "127.0.0.1")
}

// newRemoteTestVia is newRemoteTest, the remote dialing through d, and
// finding the storage node at host.
func newRemoteTestVia(t *testing.T, withQUIC bool, d transport.Dialer, host string) *remoteTest {
	t.Helper()
	s := newServerTestOver(t, withQUIC)
	s.assign(s.a.id, "/data")
	s.made(t, "/data")
	lines := &logtest.Lines{}
	creds := &credentials{dir: s.a.dir}
	address := net.JoinHostPort(host, portOf(t, s.port.addr))
	r := newRemote(newNodeClients(d, creds.certificate, creds.verifier), slog.New(lines), "db", s.record, s.storage.id, address, []string{"/data"})
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		r.run(ctx)
	}()
	stop := func() {
		cancel()
		<-ended
	}
	t.Cleanup(stop)
	return &remoteTest{serverTest: s, remote: r, lines: lines, stop: stop}
}

// waitHeld waits until the remote holds the record, and returns the hold's
// status.
func (r *remoteTest) waitHeld(t *testing.T) holdStatus {
	t.Helper()
	eventually(t, "the hold", func() bool { return r.remote.status().state == pb.StorageMountState_STORAGE_MOUNT_STATE_READY })
	return r.remote.status()
}

// lstat is an LSTAT of the /data folder itself, as its mount makes one.
func (r *remoteTest) lstat() *pb.StorageServiceCallResponse {
	return r.remote.folder("/data").call(&pb.StorageServiceCallRequest{Op: pb.StorageOp_STORAGE_OP_LSTAT, Path: "."})
}

// A StorageService client asks for no compression, on a unary call or a
// stream: on a Pi, the CPU is what's short.
func TestServiceClientAsksForNoCompression(t *testing.T) {
	headers := make(chan http.Header, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Clone()
		http.Error(w, "the test answers nothing", http.StatusNotFound)
	}))
	defer srv.Close()
	service := NewServiceClient(srv.Client(), srv.URL)
	if _, err := service.Prepare(t.Context(), &pb.StorageServicePrepareRequest{}); err == nil {
		t.Fatal("Prepare = nil, want the test server's refusal")
	}
	stream, err := service.Hold(t.Context(), &pb.StorageServiceHoldRequest{})
	if err == nil {
		_, err = stream.Receive()
	}
	if err == nil {
		t.Fatal("Hold = nil, want the test server's refusal")
	}
	for range 2 {
		h := <-headers
		for _, key := range []string{"Accept-Encoding", "Connect-Accept-Encoding", "Grpc-Accept-Encoding", "Content-Encoding", "Connect-Content-Encoding"} {
			if v := h.Get(key); strings.Contains(v, "gzip") {
				t.Errorf("a call has %s: %s, want no compression", key, v)
			}
		}
	}
}

// namedNetwork dials as net.Dialer does, but finds the host name node.test,
// which no resolver knows, at loopback, as a discovery.Dialer finds a .local
// name by mDNS.
type namedNetwork struct{ net.Dialer }

func (d *namedNetwork) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if host, port, err := net.SplitHostPort(addr); err == nil && host == "node.test" {
		addr = net.JoinHostPort("127.0.0.1", port)
	}
	return d.Dialer.DialContext(ctx, network, addr)
}

// The storage-client finds a storage node's host name through its dialer,
// over QUIC and over TCP: a discovery.Dialer resolves a .local name by mDNS.
func TestHoldDialsThroughItsDialer(t *testing.T) {
	for _, withQUIC := range []bool{true, false} {
		t.Run(fmt.Sprintf("QUIC=%v", withQUIC), func(t *testing.T) {
			r := newRemoteTestVia(t, withQUIC, &namedNetwork{}, "node.test")
			if st := r.waitHeld(t); st.overTCP == withQUIC {
				t.Errorf("the hold at node.test is over TCP: %v, want %v", st.overTCP, !withQUIC)
			}
		})
	}
}

func TestHoldUsesQUIC(t *testing.T) {
	r := newRemoteTest(t, true)
	if st := r.waitHeld(t); st.overTCP {
		t.Errorf("the hold is over TCP, want QUIC")
	}
	if resp := r.lstat(); resp.GetErrno() != 0 || resp.GetAttr().GetMode()&syscall.S_IFMT != syscall.S_IFDIR {
		t.Fatalf("LSTAT of the folder = %v", resp)
	}
	if served := r.port.served(); served["HTTP/3.0"] != 2 || len(served) != 1 {
		t.Errorf("the storage node served %v, want the Hold and the call over HTTP/3", served)
	}
	r.lines.Want(t)
}

// With UDP blocked, the hold goes over TCP, and says so once: not again when
// it is held again, still over TCP.
func TestHoldFallsBackToTCP(t *testing.T) {
	r := newRemoteTest(t, false)
	first := r.waitHeld(t)
	if !first.overTCP {
		t.Errorf("the hold is over QUIC, but the storage node serves no UDP")
	}
	_, port, _ := net.SplitHostPort(r.port.addr)
	warn := "WARN storage traffic to " + r.port.addr + " uses TCP: UDP " + port + " doesn't get through"
	if lines := r.lines.Take(); len(lines) != 1 || !strings.HasPrefix(lines[0], warn) {
		t.Fatalf("logged %q, want one line %q", lines, warn)
	}

	again := r.restart(t, first, false)
	if !again.overTCP {
		t.Fatalf("held again: %+v; want it over TCP", again)
	}
	if resp := r.lstat(); resp.GetErrno() != 0 {
		t.Fatalf("LSTAT over TCP = %v", resp)
	}
	r.lines.Want(t)
}

// After a hold over TCP, the next Hold tries QUIC afresh.
func TestHoldTriesQUICAgain(t *testing.T) {
	r := newRemoteTest(t, false)
	first := r.waitHeld(t)
	if again := r.restart(t, first, true); again.overTCP {
		t.Errorf("held again over TCP, though the storage node serves QUIC now")
	}
}

// waitBreak waits until the remote has seen its hold's stream break, and
// tried to resume it, and fails the test unless the hold is READY, of the
// generation before, all the while: the storage node keeps it for holdGrace.
// It returns the hold's status.
func (r *remoteTest) waitBreak(t *testing.T, before holdStatus) holdStatus {
	t.Helper()
	var broken holdStatus
	eventually(t, "the remote sees the break", func() bool {
		st := r.remote.status()
		if st.state != pb.StorageMountState_STORAGE_MOUNT_STATE_READY || st.generation != before.generation {
			t.Fatalf("with its stream broken, the hold is %+v; want it READY, as %+v was", st, before)
		}
		broken = st
		return !st.brokenAt.IsZero()
	})
	time.Sleep(2 * retryPause) // a Hold to resume it goes unanswered
	if st := r.remote.status(); st.state != pb.StorageMountState_STORAGE_MOUNT_STATE_READY || !st.brokenAt.Equal(broken.brokenAt) {
		t.Fatalf("as it is resumed, the hold is %+v; want it READY since the break, %+v", st, broken)
	}
	return broken
}

// restart stops the storage node's port, which breaks the hold's stream, and
// serves it again, with QUIC if withQUIC, once the remote has seen the break.
// It returns the hold that follows: the one before, resumed, READY all the
// while.
func (r *remoteTest) restart(t *testing.T, before holdStatus, withQUIC bool) holdStatus {
	t.Helper()
	r.port.stop()
	r.waitBreak(t, before)
	r.port = r.cluster.serveAt(t, r.port.addr, r.storage, r.server, withQUIC)
	var again holdStatus
	eventually(t, "the hold resumed", func() bool {
		again = r.remote.status()
		if again.state != pb.StorageMountState_STORAGE_MOUNT_STATE_READY {
			t.Fatalf("as it is resumed, the hold is %+v; want it READY", again)
		}
		return again.brokenAt.IsZero()
	})
	if again.generation != before.generation {
		t.Fatalf("held again: %+v, after %+v; want the hold resumed", again, before)
	}
	return again
}

// create creates file in the /data folder over the remote, open to write,
// writes data to it, and returns its handle.
func (r *remoteTest) create(t *testing.T, file, data string) uint64 {
	t.Helper()
	folder := r.remote.folder("/data")
	created := folder.call(&pb.StorageServiceCallRequest{Op: pb.StorageOp_STORAGE_OP_CREATE, Path: file, Flags: writable, Mode: 0o644})
	if created.GetErrno() != 0 {
		t.Fatalf("CREATE = %v", created)
	}
	if written := folder.call(&pb.StorageServiceCallRequest{Op: pb.StorageOp_STORAGE_OP_WRITE, Handle: created.GetHandle(), Data: []byte(data)}); written.GetErrno() != 0 {
		t.Fatalf("WRITE = %v", written)
	}
	return created.GetHandle()
}

// read reads the file open under handle in the /data folder over the remote.
func (r *remoteTest) read(t *testing.T, handle uint64) *pb.StorageServiceCallResponse {
	t.Helper()
	return r.remote.folder("/data").call(&pb.StorageServiceCallRequest{Op: pb.StorageOp_STORAGE_OP_READ, Handle: handle, Size: 10})
}

// A hold whose stream breaks, and comes back inside the grace, is resumed: it
// keeps its generation, and the files opened under it, as when a renewed
// certificate closes the client's connections.
func TestHoldResumesInsideGrace(t *testing.T) {
	r := newRemoteTest(t, true)
	first := r.waitHeld(t)
	handle := r.create(t, "file", "kept")
	r.restart(t, first, true)
	if read := r.read(t, handle); read.GetErrno() != 0 || string(read.GetData()) != "kept" {
		t.Fatalf("READ with the handle from before the break = %v; want %q", read, "kept")
	}
}

// A hold whose stream comes back after the grace is a new hold: the files
// opened under the one before are closed.
func TestHoldAfterGraceIsNew(t *testing.T) {
	r := newRemoteTest(t, true)
	first := r.waitHeld(t)
	handle := r.create(t, "file", "kept")
	r.port.stop()
	r.waitBroken(t)
	r.clock.Advance(holdGrace)
	eventually(t, "the hold ends", func() bool { _, held := r.gate.callable(r.record, r.a.id); return !held })
	r.port = r.cluster.serveAt(t, r.port.addr, r.storage, r.server, true)
	eventually(t, "a new hold", func() bool {
		st := r.remote.status()
		return st.state == pb.StorageMountState_STORAGE_MOUNT_STATE_READY && st.generation == first.generation+1
	})
	if read := r.read(t, handle); read.GetErrno() != uint32(syscall.EIO) {
		t.Fatalf("READ with a handle from the hold before = %v, want errno EIO", read)
	}
}

// A hold whose stream breaks, and isn't resumed, is READY for holdGrace from
// the break, and then OFFLINE: the storage node has ended it.
func TestHoldOfflineAfterGrace(t *testing.T) {
	r := newRemoteTest(t, true)
	first := r.waitHeld(t)
	r.port.stop()
	broken := r.waitBreak(t, first)
	eventually(t, "the grace passes", func() bool {
		return r.remote.status().state != pb.StorageMountState_STORAGE_MOUNT_STATE_READY
	})
	if st, after := r.remote.status(), time.Since(broken.brokenAt); st.state != pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE || after < holdGrace || st.generation != first.generation {
		t.Errorf("%v after the break, the hold is %+v; want it OFFLINE once %v had passed", after, st, holdGrace)
	}
}

// A remote that stops lets its record go: the storage node ends the hold at
// once, with no grace.
func TestRemoteLetsGoAsItStops(t *testing.T) {
	r := newRemoteTest(t, true)
	r.waitHeld(t)
	r.stop()
	if _, held := r.gate.callable(r.record, r.a.id); held {
		t.Fatal("once the remote stopped, the storage node still keeps its hold")
	}
}

// With the storage node gone, a file operation is retried for RetryFor, then
// fails with EIO.
func TestRemoteRetriesThenEIO(t *testing.T) {
	r := newRemoteTest(t, true)
	r.waitHeld(t)
	r.port.stop()

	start := time.Now()
	resp := r.lstat()
	took := time.Since(start)
	if resp.GetErrno() != uint32(syscall.EIO) {
		t.Fatalf("LSTAT with the storage node gone = %v, want errno EIO", resp)
	}
	if took < RetryFor || took > RetryFor+AttemptTimeout {
		t.Errorf("LSTAT failed after %v, want it retried for %v", took, RetryFor)
	}
}

// A storage node back within RetryFor, and the hold's grace, is held again,
// the hold resumed, and the operation waiting for it succeeds.
func TestRemoteSurvivesBlip(t *testing.T) {
	r := newRemoteTest(t, true)
	first := r.waitHeld(t)
	r.port.stop()

	answer := make(chan *pb.StorageServiceCallResponse, 1)
	start := time.Now()
	go func() { answer <- r.lstat() }()
	time.Sleep(3 * time.Second)
	r.port = r.cluster.serveAt(t, r.port.addr, r.storage, r.server, true)

	resp := <-answer
	if took := time.Since(start); resp.GetErrno() != 0 || took >= RetryFor {
		t.Fatalf("LSTAT across a 3-second outage = %v after %v, want success", resp, took)
	}
	if again := r.remote.status(); again.generation != first.generation {
		t.Errorf("after the outage, the hold is %+v; want the one before, %+v, resumed", again, first)
	}
}

// The kernel interrupts a FUSE request whenever a signal reaches its caller,
// as the Go runtime's own signals do all the time, and go-fuse then cancels
// the request's context. A remote call runs on to its answer: Go's statfs,
// like most of its system calls, doesn't retry EINTR, so Podman would fail.
func TestRemoteCallOutlastsAnInterrupt(t *testing.T) {
	r := newRemoteTest(t, true)
	r.waitHeld(t)
	r.port.stop()
	eventually(t, "the remote sees the break", func() bool { return !r.remote.status().brokenAt.IsZero() })

	interrupt := make(chan struct{})
	ctx := &fuse.Context{Cancel: interrupt} // as go-fuse makes it for a request
	n := &fsNode{files: r.remote.folder("/data")}
	var out fuse.StatfsOut
	answer := make(chan syscall.Errno, 1)
	go func() { answer <- n.Statfs(ctx, &out) }()
	time.Sleep(retryPause / 2) // the call waits for its storage node
	close(interrupt)
	select {
	case errno := <-answer:
		t.Fatalf("an interrupted Statfs = %v at once; want it to wait for its storage node", errno)
	case <-time.After(2 * retryPause):
	}

	r.port = r.cluster.serveAt(t, r.port.addr, r.storage, r.server, true)
	if errno := <-answer; errno != 0 || out.Bsize == 0 {
		t.Fatalf("an interrupted Statfs = %v, %+v; want the storage node's answer", errno, out)
	}
}

// A remote that stops, as its storage-client does, ends at once, with EIO, a
// file operation still waiting on a storage node that doesn't answer, and
// any made after: it would otherwise hold its mount's end, and the client's,
// until RetryFor.
func TestRemoteStopEndsCallsAtOnce(t *testing.T) {
	r := newRemoteTest(t, true)
	r.waitHeld(t)
	r.port.stop()
	answer := make(chan *pb.StorageServiceCallResponse, 1)
	go func() { answer <- r.lstat() }()
	time.Sleep(retryPause) // the call waits for its storage node

	r.remote.stop()
	select {
	case resp := <-answer:
		if resp.GetErrno() != uint32(syscall.EIO) {
			t.Errorf("a call waiting as the remote stopped = %v, want errno EIO", resp)
		}
	case <-time.After(retryPause):
		t.Fatalf("a call waiting as the remote stopped hasn't ended within %v", retryPause)
	}
	start := time.Now()
	if resp := r.lstat(); resp.GetErrno() != uint32(syscall.EIO) || time.Since(start) >= retryPause {
		t.Errorf("a call after the remote stopped = %v after %v, want errno EIO at once", resp, time.Since(start))
	}
}

// Each end of a hold has its state, and a few words for the page: the raw
// error never reaches it. A storage node that refuses the hold because its
// records lag the assignment reads as waiting, not failed.
func TestHoldOutcome(t *testing.T) {
	remote := func(code connect.Code) error {
		return fmt.Errorf("hold: %w", connect.NewError(code, "storage: raw text").WithRemote())
	}
	for _, c := range []struct {
		name    string
		err     error
		wasHeld bool
		state   pb.StorageMountState
		detail  string
	}{
		{"end of stream", io.EOF, true, pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, "the storage node ended the hold"},
		{"no answer", errors.New("dial: connection refused"), false, pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, "no answer"},
		{"local error", connect.NewError(connect.CodeUnavailable, "storage: raw text"), false, pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, "no answer"},
		{"not ready", remote(connect.CodeUnavailable), false, pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, "not ready"},
		{"not assigned", remote(connect.CodePermissionDenied), false, pb.StorageMountState_STORAGE_MOUNT_STATE_UNPREPARED, "not granted yet"},
		{"missing", remote(connect.CodeNotFound), false, pb.StorageMountState_STORAGE_MOUNT_STATE_MISSING, "a folder is gone"},
		{"not made", remote(connect.CodeFailedPrecondition), false, pb.StorageMountState_STORAGE_MOUNT_STATE_UNPREPARED, "not prepared"},
		{"taken over", remote(connect.CodeFailedPrecondition), true, pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, "the storage node ended the hold"},
		{"refused", remote(connect.CodeInvalidArgument), false, pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, "the storage node refused it"},
	} {
		state, detail := holdOutcome(c.err, c.wasHeld)
		if state != c.state || detail != c.detail {
			t.Errorf("%s: holdOutcome = %v, %q; want %v, %q", c.name, state, detail, c.state, c.detail)
		}
	}
}
