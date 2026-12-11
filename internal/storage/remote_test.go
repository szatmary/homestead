package storage

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/logtest"
)

// remoteTest is node a holding the serverTest's record, its folder for /data
// made, as a's storage-client holds it.
type remoteTest struct {
	*serverTest
	remote *remote
	lines  *logtest.Lines
}

func newRemoteTest(t *testing.T, withQUIC bool) *remoteTest {
	t.Helper()
	s := newServerTestOver(t, withQUIC)
	s.assign(s.a.id, "/data")
	s.made(t, "/data")
	lines := &logtest.Lines{}
	creds := &credentials{dir: s.a.dir}
	r := newRemote(newNodeClients(creds.certificate, creds.verifier), slog.New(lines), "db", s.record, s.storage.id, s.port.addr, []string{"/data"})
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		r.run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-ended
	})
	return &remoteTest{serverTest: s, remote: r, lines: lines}
}

// waitHeld waits until the remote holds the record, and returns the hold's
// status.
func (r *remoteTest) waitHeld(t *testing.T) holdStatus {
	t.Helper()
	eventually(t, "the hold", func() bool { return r.remote.status().state == pb.StorageMountState_STORAGE_MOUNT_STATE_READY })
	return r.remote.status()
}

// lstat is an LSTAT of the /data folder itself, as its mount makes one.
func (r *remoteTest) lstat(ctx context.Context) *pb.StorageServiceCallResponse {
	return r.remote.folder("/data").call(ctx, &pb.StorageServiceCallRequest{Op: pb.StorageOp_STORAGE_OP_LSTAT, Path: "."})
}

func TestHoldUsesQUIC(t *testing.T) {
	r := newRemoteTest(t, true)
	if st := r.waitHeld(t); st.overTCP {
		t.Errorf("the hold is over TCP, want QUIC")
	}
	if resp := r.lstat(t.Context()); resp.GetErrno() != 0 || resp.GetAttr().GetMode()&syscall.S_IFMT != syscall.S_IFDIR {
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
	if resp := r.lstat(t.Context()); resp.GetErrno() != 0 {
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

// restart stops the storage node's port, and serves it again, with QUIC if
// withQUIC, once the hold has ended. It returns the hold that follows the
// one before.
func (r *remoteTest) restart(t *testing.T, before holdStatus, withQUIC bool) holdStatus {
	t.Helper()
	r.port.stop()
	eventually(t, "the hold ends", func() bool { return r.remote.status().state != pb.StorageMountState_STORAGE_MOUNT_STATE_READY })
	r.port = r.cluster.serveAt(t, r.port.addr, r.storage, r.server, withQUIC)
	again := r.waitHeld(t)
	if again.generation == before.generation {
		t.Fatalf("held again: %+v, after %+v; want a new hold", again, before)
	}
	return again
}

// With the storage node gone, a file operation is retried for RetryFor, then
// fails with EIO.
func TestRemoteRetriesThenEIO(t *testing.T) {
	r := newRemoteTest(t, true)
	r.waitHeld(t)
	r.port.stop()

	start := time.Now()
	resp := r.lstat(t.Context())
	took := time.Since(start)
	if resp.GetErrno() != uint32(syscall.EIO) {
		t.Fatalf("LSTAT with the storage node gone = %v, want errno EIO", resp)
	}
	if took < RetryFor || took > RetryFor+AttemptTimeout {
		t.Errorf("LSTAT failed after %v, want it retried for %v", took, RetryFor)
	}
}

// A storage node back within RetryFor is held again, and the operation
// waiting for it succeeds.
func TestRemoteSurvivesBlip(t *testing.T) {
	r := newRemoteTest(t, true)
	first := r.waitHeld(t)
	r.port.stop()

	answer := make(chan *pb.StorageServiceCallResponse, 1)
	start := time.Now()
	go func() { answer <- r.lstat(context.Background()) }()
	time.Sleep(3 * time.Second)
	r.port = r.cluster.serveAt(t, r.port.addr, r.storage, r.server, true)

	resp := <-answer
	if took := time.Since(start); resp.GetErrno() != 0 || took >= RetryFor {
		t.Fatalf("LSTAT across a 3-second outage = %v after %v, want success", resp, took)
	}
	if again := r.remote.status(); again.generation == first.generation {
		t.Errorf("the record wasn't held again after the outage: %+v", again)
	}
}
