package storage

import (
	"context"
	"fmt"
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

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// stopServer stops hub1's server cleanly, giving the calls running limit.
func (s *shareTest) stopServer(limit time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	s.server.Stop(ctx)
}

// update replaces hub1's server by a new one, as an update does: the old
// one stops cleanly.
func (s *shareTest) update(t *testing.T) {
	t.Helper()
	s.stopServer(10 * time.Second)
	s.port.shutdown()
	s.server.SetView(nil)
	s.start(t, s.media())
}

// gate is the files of a session whose first call of op waits, before it
// runs, until released.
type gate struct {
	fileServer
	op      pb.FileOp
	first   sync.Once
	entered chan struct{} // closed as that call comes
	release chan struct{}
}

func (g *gate) call(req *pb.FileCallRequest) *pb.FileCallResponse {
	if req.GetOp() == g.op {
		g.first.Do(func() {
			close(g.entered)
			<-g.release
		})
	}
	return g.fileServer.call(req)
}

// hold has the first call of op in node a's session wait as it runs.
func (s *shareTest) hold(op pb.FileOp) *gate {
	s.server.mu.Lock()
	defer s.server.mu.Unlock()
	sess := s.server.sessions[mediaID][s.a.id]
	sess.mu.Lock() // after the last call, which finish ended under it
	defer sess.mu.Unlock()
	g := &gate{fileServer: sess.files, op: op, entered: make(chan struct{}), release: make(chan struct{})}
	sess.files = g
	return g
}

// waitStopping waits until hub1's server takes no more calls.
func (s *shareTest) waitStopping(t *testing.T) {
	t.Helper()
	eventually(t, "the server is stopping", func() bool {
		s.server.mu.Lock()
		defer s.server.mu.Unlock()
		return s.server.stopping
	})
}

func rename(from, to string) *pb.FileCallRequest {
	return &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RENAME, Path: from, NewPath: to}
}

// A rename sent as the server stops, while it finishes another call, isn't
// run there, and is once by the next server.
func TestStopNotRunIsResent(t *testing.T) {
	s := newShareTest(t)
	r, breaks := s.openRemote(t)
	create(t, r, "old", writable)
	g := s.hold(pb.FileOp_FILE_OP_MKDIR)
	made, renamed := make(chan *pb.FileCallResponse, 1), make(chan *pb.FileCallResponse, 1)
	go func() { made <- r.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "dir", Mode: 0o755}) }()
	<-g.entered
	updated := make(chan struct{})
	go func() {
		defer close(updated)
		s.update(t)
	}()
	s.waitStopping(t)
	go func() { renamed <- r.call(rename("old", "new")) }()
	time.Sleep(retryPause / 4) // it is refused
	if _, err := os.Stat(filepath.Join(s.folder, "old")); err != nil {
		t.Errorf("the server ran a rename as it stopped: %v", err)
	}
	close(g.release)
	for what, done := range map[string]chan *pb.FileCallResponse{"the MKDIR running": made, "the rename not run": renamed} {
		if got := syscall.Errno((<-done).GetErrno()); got != 0 {
			t.Errorf("%s = %v, want success", what, got)
		}
	}
	<-updated
	wantInFolder(t, s.folder, "new", "")
	wantWorking(t, r, breaks)
}

// A call that ran, whose answer is lost, gets it from the stopping server's
// notice, and isn't run again: a file it renamed or created is opened again
// where it is.
func TestStopAnswerInNotice(t *testing.T) {
	t.Run("a rename", func(t *testing.T) {
		s := newShareTest(t)
		r, breaks := s.openRemote(t)
		fh := create(t, r, "old", writable)
		ran := s.loseAnswer(t, pb.FileOp_FILE_OP_RENAME)
		done := make(chan *pb.FileCallResponse, 1)
		go func() { done <- r.call(rename("old", "new")) }()
		<-ran
		s.update(t)
		if got := syscall.Errno((<-done).GetErrno()); got != 0 {
			t.Errorf("a rename whose answer was lost = %v, want the notice's, success", got)
		}
		mustCall(t, r, writeAt(fh, 0, "moved"))
		wantInFolder(t, s.folder, "new", "moved")
		wantWorking(t, r, breaks)
	})
	t.Run("an exclusive create", func(t *testing.T) {
		s := newShareTest(t)
		r, breaks := s.openRemote(t)
		ran := s.loseAnswer(t, pb.FileOp_FILE_OP_CREATE)
		done := make(chan *pb.FileCallResponse, 1)
		go func() {
			done <- r.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "file", Flags: &pb.FileOpenFlags{Write: true, Exclusive: true}, Mode: 0o644})
		}()
		<-ran
		s.update(t)
		resp := <-done
		if got := syscall.Errno(resp.GetErrno()); got != 0 {
			t.Fatalf("a CREATE whose answer was lost = %v, want the notice's, success", got)
		}
		mustCall(t, r, writeAt(resp.GetHandle(), 0, "data"))
		wantInFolder(t, s.folder, "file", "data")
		wantWorking(t, r, breaks)
	})
}

// A rename still running once the server may wait no longer may yet run: it
// fails. A sync, which may be repeated, goes on in the next server.
func TestStopRunningCallGetsEIO(t *testing.T) {
	for what, tc := range map[string]struct {
		req  func(fh uint64) *pb.FileCallRequest
		want syscall.Errno
	}{
		"a rename": {func(uint64) *pb.FileCallRequest { return rename("old", "new") }, syscall.EIO},
		"a sync": {func(fh uint64) *pb.FileCallRequest {
			return &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: fh}
		}, 0},
	} {
		t.Run(what, func(t *testing.T) {
			s := newShareTest(t)
			r, breaks := s.openRemote(t)
			create(t, r, "old", writable)
			kept := create(t, r, "kept", writable)
			req := tc.req(kept)
			g := s.hold(req.GetOp())
			done := make(chan *pb.FileCallResponse, 1)
			go func() { done <- r.call(req) }()
			<-g.entered
			r.mu.Lock()
			sess := r.session
			r.mu.Unlock()
			s.stopServer(retryPause / 4)
			<-sess.calls.Done() // the notice is in, before the call's own answer
			close(g.release)
			s.port.shutdown()
			s.server.SetView(nil)
			s.start(t, s.media())
			if got := syscall.Errno((<-done).GetErrno()); got != tc.want {
				t.Errorf("%s still running = %v, want %v", what, got, tc.want)
			}
			mustCall(t, r, writeAt(kept, 0, "after"))
			wantInFolder(t, s.folder, "kept", "after")
			wantWorking(t, r, breaks)
		})
	}
}

// An AwaitStop that comes once the server has begun to stop is answered at
// once, with the answers its node may lack, and the server then waits no
// longer; a Call and an Open are refused, the Call as one not run.
func TestStopLateAwait(t *testing.T) {
	s := newShareTest(t)
	client, ctx := s.client(t, s.a)
	session := s.open(t, s.a)
	s.create(t, s.a, session, "file")
	stopped := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(stopped)
		s.stopServer(10 * time.Second)
	}()
	s.waitStopping(t)
	if _, err := s.call(t, s.a, session, rename("file", "new")); !IsCallNotSent(err) {
		t.Errorf("a Call of a stopping server = %v, want it refused as not run", err)
	}
	_, err := client.Open(ctx, &pb.ShareServiceOpenRequest{ShareId: mediaID})
	wantCode(t, "Open of a stopping server", err, connect.CodeUnavailable)
	notice, err := client.AwaitStop(ctx, &pb.ShareServiceAwaitStopRequest{ShareId: mediaID, Session: session})
	if err != nil {
		t.Fatal(err)
	}
	if a := notice.GetAnswers(); len(a) != 1 || a[0].GetNumber() != 1 || a[0].GetResult().GetHandle() == 0 || len(notice.GetRunning()) != 0 {
		t.Errorf("the notice is %v, want the CREATE's answer alone", notice)
	}
	<-stopped
	if took := time.Since(start); took >= noticeLimit {
		t.Errorf("the server stopped after %v, though its one session had its notice", took)
	}
}

// A node that never asks holds the stopping server up for noticeLimit, and
// no longer; and an AwaitStop that waits doesn't keep a session no one uses.
func TestStopWithoutAwait(t *testing.T) {
	t.Run("never asks", func(t *testing.T) {
		t.Parallel()
		s := newShareTest(t)
		s.open(t, s.a)
		start := time.Now()
		s.stopServer(time.Millisecond)
		if took := time.Since(start); took < noticeLimit || took > 2*noticeLimit {
			t.Errorf("the server stopped after %v, want %v", took, noticeLimit)
		}
		s.wantLogged(t, false, "didn't ask", "unasked=1")
	})
	t.Run("only waits", func(t *testing.T) {
		t.Parallel()
		s := newShareTest(t)
		s.server.abandonedAfter = retryPause / 4
		client, ctx := s.client(t, s.a)
		_, err := client.AwaitStop(ctx, &pb.ShareServiceAwaitStopRequest{ShareId: mediaID, Session: s.open(t, s.a)})
		wantCode(t, "AwaitStop of a session gone unused", err, connect.CodeNotFound)
	})
}

// The notice of a share no longer wanted breaks it, as its session's end
// does: its calls fail at once.
func TestStopShareLeft(t *testing.T) {
	s := newShareTest(t)
	r, breaks := s.openRemote(t)
	r.leave()
	s.stopServer(time.Second)
	<-r.calls.Done()
	done := make(chan *pb.FileCallResponse, 1)
	go func() { done <- r.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."}) }()
	select {
	case resp := <-done:
		if got := syscall.Errno(resp.GetErrno()); got != syscall.EIO {
			t.Errorf("LSTAT = %v, want EIO", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("LSTAT didn't return")
	}
	wantBroken(t, r, breaks, "lost the connection to hub1")
}

// A port that closes and opens again, its server running on, as when its
// node's role changes, ends no session and sends no notice, and the notice
// of a later stop still comes.
func TestPortRestartKeepsSessions(t *testing.T) {
	s := newShareTest(t)
	r, breaks := s.openRemote(t)
	fh := create(t, r, "file", writable)
	r.mu.Lock()
	sess := r.session
	r.mu.Unlock()
	s.port.stop()
	s.port = s.cluster.serveAt(t, s.port.addr, s.hub, s.server)
	mustCall(t, r, writeAt(fh, 0, "one"))
	r.mu.Lock()
	if r.session != sess || sess.notice != nil {
		t.Errorf("the port's restart ended the session, with notice %v", sess.notice)
	}
	r.mu.Unlock()
	s.update(t)
	mustCall(t, r, writeAt(fh, 3, "two"))
	if sess.notice == nil {
		t.Error("the server stopped, and its session had no notice")
	}
	wantInFolder(t, s.folder, "file", "onetwo")
	wantWorking(t, r, breaks)
}

// Two updates in a row, under containers that append, create and rename,
// fail no call, and apply each once.
func TestUpdateTwice(t *testing.T) {
	s := newShareTest(t)
	r, breaks := s.openRemote(t)
	var stop atomic.Bool
	var writers sync.WaitGroup
	const n = 4
	var want [n]strings.Builder
	for w := range n {
		log := create(t, r, fmt.Sprintf("log%d", w), &pb.FileOpenFlags{Write: true, Append: true})
		writers.Go(func() {
			for i := 0; !stop.Load(); i++ {
				line := fmt.Sprintf("%d\n", i)
				want[w].WriteString(line)
				temp, final := fmt.Sprintf("temp%d", w), fmt.Sprintf("file%d-%d", w, i)
				wantErrno(t, r, "an append", writeAt(log, 0, line), 0)
				made := r.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: temp, Flags: &pb.FileOpenFlags{Write: true, Exclusive: true}, Mode: 0o644})
				if made.GetErrno() != 0 {
					t.Errorf("an exclusive CREATE = %v", syscall.Errno(made.GetErrno()))
				}
				wantErrno(t, r, "a rename", rename(temp, final), 0)
				wantErrno(t, r, "a WRITE", writeAt(made.GetHandle(), 0, line), 0)
				wantErrno(t, r, "a RELEASE", &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: made.GetHandle()}, 0)
				if t.Failed() {
					return
				}
			}
		})
	}
	for range 2 {
		time.Sleep(retryPause / 4)
		s.update(t)
	}
	time.Sleep(2 * retryPause)
	stop.Store(true)
	writers.Wait()
	for w := range n {
		wantInFolder(t, s.folder, fmt.Sprintf("log%d", w), want[w].String())
		for i, line := range slices.Collect(strings.Lines(want[w].String())) {
			wantInFolder(t, s.folder, fmt.Sprintf("file%d-%d", w, i), line)
		}
	}
	wantWorking(t, r, breaks)
}

// A daemon that passes the calls on restarts, its connection's end lost on
// the way, and then the services behind it stop. An append sent over the dead
// connection never ran: the node learns so from the services' notice, which
// waits for it, and the append runs once, in the next services. The node,
// which has a call to send, finds the connection dead as soon as the new
// daemon answers.
func TestStopWaitsForALostConnection(t *testing.T) {
	for what, tc := range map[string]struct {
		unheard time.Duration // how long the new daemon's answers are lost
		within  time.Duration
	}{
		"the new daemon answers at once": {0, 5 * time.Second},
		"its first handshakes fail":      {12 * time.Second, noticeLimit},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			s := newShareTest(t)
			r, breaks := s.openRemote(t)
			log := create(t, r, "log", &pb.FileOpenFlags{Write: true, Append: true})
			mustCall(t, r, writeAt(log, 0, "one\n"))
			s.port.muted.Store(true)
			s.port.stop()
			done := make(chan *pb.FileCallResponse, 1)
			go func() { done <- r.call(writeAt(log, 0, "two\n")) }()
			time.Sleep(retryPause / 4) // it is sent to no one
			s.port = s.cluster.serveAt(t, s.port.addr, s.hub, s.server)
			s.port.muted.Store(tc.unheard > 0)
			port := s.port
			time.AfterFunc(tc.unheard, func() { port.muted.Store(false) })
			start := time.Now()
			s.stopServer(10 * time.Second)
			if took := time.Since(start); took >= tc.within {
				t.Errorf("the server stopped after %v, want its node to have its notice within %v", took, tc.within)
			}
			s.port.shutdown()
			s.server.SetView(nil)
			s.start(t, s.media())
			if got := syscall.Errno((<-done).GetErrno()); got != 0 {
				t.Errorf("an append sent over a dead connection = %v, want success", got)
			}
			s.wantLogged(t, false, "was resumed", "notice=true")
			mustCall(t, r, writeAt(log, 0, "three\n"))
			wantInFolder(t, s.folder, "log", "one\ntwo\nthree\n")
			wantWorking(t, r, breaks)
		})
	}
}
