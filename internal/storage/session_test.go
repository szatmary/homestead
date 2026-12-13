package storage

import (
	"context"
	"os"
	"path/filepath"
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
	sess := newSession(f, dir, time.Hour, func(*session) {})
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
		resp, err := sess.run(context.Background(), 1, 1, open)
		if err != nil {
			t.Error(err)
		}
		first <- resp
	}()
	waitRunning(t, sess, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := sess.run(ctx, 1, 1, open); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("the repeat, its request ended = %v, want %v", err, connect.CodeUnavailable)
	}
	finish()
	want := <-first
	if got, err := sess.run(context.Background(), 1, 1, open); err != nil || got != want {
		t.Errorf("the repeat sent again = %v, %v; want the first run's answer, %v", got, err, want)
	}
}
