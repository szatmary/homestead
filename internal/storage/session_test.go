package storage

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// testSession returns a session of a new folder, which is never given up,
// and the folder's path.
func testSession(t *testing.T) (*session, string) {
	t.Helper()
	f, dir := testFolder(t, 1)
	sess := newSession(f, ServedShare{Folder: dir}, time.Hour, func(*session) {})
	t.Cleanup(func() { sess.unused.Stop() })
	return sess, dir
}

// blockingOpen makes a FIFO in the session's folder, at dir, and returns a
// call that opens it to read, which runs until open lets it, and open:
// opening the FIFO to write lets the call finish.
func blockingOpen(t *testing.T, dir string) (call *pb.FileCallRequest, open func()) {
	t.Helper()
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	opened := false
	open = func() {
		if opened {
			return
		}
		opened = true
		w, err := os.OpenFile(filepath.Join(dir, "fifo"), os.O_WRONLY, 0)
		if err != nil {
			t.Error(err)
			return
		}
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(open)
	return &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: "fifo", Flags: &pb.FileOpenFlags{}}, open
}

// waitRunning waits until sess holds call number, as it does from the
// moment the call begins to run.
func waitRunning(t *testing.T, sess *session, number uint64) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		sess.mu.Lock()
		_, ok := sess.changes[number]
		sess.mu.Unlock()
		if ok {
			return
		}
	}
	t.Fatalf("call %d never ran", number)
}

// A call sent again while its first run goes on, whose own request ends, as
// it does as the serving node's run ends, answers Unavailable: the node
// sends it again, and gets the first run's answer then.
func TestSessionRepeatOfACallRunningAnswersUnavailable(t *testing.T) {
	sess, dir := testSession(t)
	open, finish := blockingOpen(t, dir)
	first := make(chan *pb.FileCallResponse, 1)
	go func() {
		resp, err := sess.run(context.Background(), 1, nil, open)
		if err != nil {
			t.Error(err)
		}
		first <- resp
	}()
	waitRunning(t, sess, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := sess.run(ctx, 1, nil, open); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("the repeat, its request ended = %v, want %v", err, connect.CodeUnavailable)
	}
	finish()
	want := <-first
	if got, err := sess.run(context.Background(), 1, nil, open); err != nil || got != want {
		t.Errorf("the repeat sent again = %v, %v; want the first run's answer, %v", got, err, want)
	}
}

// held returns the numbers of the calls whose answers sess holds, or that
// run.
func held(sess *session) []uint64 {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return slices.Sorted(maps.Keys(sess.changes))
}

// A session holds the answers only of the calls its node awaits, and of
// those numbered after the latest it heard of: one call that never ends
// doesn't make it hold the answer of every call after it. A copy of a call
// answered, which comes late, is refused.
func TestSessionHoldsTheAnswersOfTheCallsAwaited(t *testing.T) {
	sess, dir := testSession(t)
	open, finish := blockingOpen(t, dir)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := sess.run(context.Background(), 1, nil, open); err != nil {
			t.Error(err)
		}
	}()
	waitRunning(t, sess, 1)
	mkdir := func(n uint64) *pb.FileCallRequest {
		return &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: fmt.Sprintf("d%d", n), Mode: 0o755}
	}
	for n := uint64(2); n <= 50; n++ {
		if resp, err := sess.run(context.Background(), n, []uint64{1}, mkdir(n)); err != nil || resp.GetErrno() != 0 {
			t.Fatalf("MKDIR %d = %v, %v", n, resp, err)
		}
		if got := held(sess); !slices.Equal(got, []uint64{1, n}) {
			t.Fatalf("after call %d the session holds %v, want [1 %d]", n, got, n)
		}
	}
	_, err := sess.run(context.Background(), 49, []uint64{1}, mkdir(49))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("a late copy of call 49 = %v, want %v", err, connect.CodeFailedPrecondition)
	}
	if resp, err := sess.run(context.Background(), 50, []uint64{1}, mkdir(50)); err != nil || resp.GetErrno() != 0 {
		t.Errorf("call 50 sent again = %v, %v; want its first answer", resp, err)
	}
	finish()
	<-done
	if _, err := sess.run(context.Background(), 51, nil, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."}); err != nil {
		t.Fatal(err)
	}
	if got := held(sess); len(got) != 0 {
		t.Errorf("with no call awaited, the session holds %v, want none", got)
	}
}

// A call that says it awaits one not numbered below it is refused, as is
// one with no number.
func TestSessionRefusesACallNumberedAmiss(t *testing.T) {
	sess, _ := testSession(t)
	lstat := &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."}
	for what, call := range map[string]struct {
		number   uint64
		awaiting []uint64
	}{
		"no number":                      {0, nil},
		"awaiting itself":                {3, []uint64{3}},
		"awaiting one after it":          {3, []uint64{4}},
		"awaiting a call with no number": {3, []uint64{0}},
	} {
		if _, err := sess.run(context.Background(), call.number, call.awaiting, lstat); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("a call with %s = %v, want %v", what, err, connect.CodeInvalidArgument)
		}
	}
}

// A share names its folder in a log: a folder by its path on the node, a
// Cluster folder by its path in its container.
func TestServedShareNamesItsFolder(t *testing.T) {
	if got := (ServedShare{Folder: "/srv/films"}).where(); got != "/srv/films" {
		t.Errorf("a folder's share names %q, want its path", got)
	}
	clusterFolders := ServedShare{Cluster: &CopyInCharge{f: &mirroredFolder{container: "app1", path: "/data"}}}
	if got := clusterFolders.where(); got != "/data in app1" {
		t.Errorf("a Cluster folder's share names %q, want %q", got, "/data in app1")
	}
}
