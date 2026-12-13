package storage

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ca"
)

// remoteMedia is Media as node a mounts it from hub1, at the shareTest's
// port.
func (s *shareTest) remoteMedia() *pb.StorageShare {
	return &pb.StorageShare{Id: mediaID, Name: "Media", NodeId: s.hub.id.String(), NodeName: s.nodeName, At: &pb.StorageShare_Address{Address: s.port.addr}}
}

// openRemote opens node a's session of Media until the end of the test, and
// returns it, and a count of its breaks.
func (s *shareTest) openRemote(t *testing.T) (*remoteShare, *atomic.Int32) {
	t.Helper()
	breaks := &atomic.Int32{}
	r, err := openRemoteShare(t.Context(), s.a.h3Client(), s.remoteMedia(), slog.New(slog.DiscardHandler), func() { breaks.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.close(); err != nil {
			t.Error(err)
		}
	})
	return r, breaks
}

// mustCall runs req in r, and fails the test unless it succeeds.
func mustCall(t *testing.T, r fileServer, req *pb.FileCallRequest) *pb.FileCallResponse {
	t.Helper()
	resp := r.call(req)
	if resp.GetErrno() != 0 {
		t.Fatalf("%v = %v", req.GetOp(), syscall.Errno(resp.GetErrno()))
	}
	return resp
}

// A share on another node serves its folder there: what is written through
// it is in the folder, and what another writes appends at its end.
func TestRemoteShareServesTheFolder(t *testing.T) {
	s := newShareTest(t)
	r, _ := s.openRemote(t)
	created := mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "log", Flags: &pb.FileOpenFlags{Write: true, Append: true}, Mode: 0o644})
	mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: created.GetHandle(), Data: []byte("one ")})
	// Another node writes past the end this node knows.
	if err := os.WriteFile(filepath.Join(s.folder, "log"), []byte("one two "), 0o644); err != nil {
		t.Fatal(err)
	}
	mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: created.GetHandle(), Offset: 4, Data: []byte("three")})
	mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RENAME, Path: "log", NewPath: "kept"})
	if data, err := os.ReadFile(filepath.Join(s.folder, "kept")); err != nil || string(data) != "one two three" {
		t.Errorf("the share's folder holds %q, %v; want \"one two three\"", data, err)
	}
	if got := r.problem(); got != nil {
		t.Errorf("problem() = %v, want nil", got)
	}
}

// A session that doesn't open says why, in a few words that name the node.
func TestOpenRemoteShareSaysWhyNot(t *testing.T) {
	for want, change := range map[string]func(s *shareTest){
		"hub1 is offline": func(s *shareTest) { s.port.stop() },
		"waiting for hub1": func(s *shareTest) {
			s.server.SetView(ShareView{mediaID: {Folder: s.folder, Callers: []uuid.UUID{s.b.id}}})
		},
		"no such folder on hub1": func(s *shareTest) { os.Remove(s.folder) },
		"hub1 refused this node": func(s *shareTest) { s.cluster.setMember(s.a.id, ca.Removed()) },
	} {
		t.Run(want, func(t *testing.T) {
			s := newShareTest(t)
			change(s)
			_, err := openRemoteShare(t.Context(), s.a.h3Client(), s.remoteMedia(), slog.New(slog.DiscardHandler), func() {})
			if err == nil || err.Error() != want {
				t.Errorf("openRemoteShare = %v, want %q", err, want)
			}
		})
	}
}

// A call made while the share's node is away waits for it, and goes on in
// the same session once the node is back: the files open stay open.
func TestRemoteShareWaitsOutABlip(t *testing.T) {
	s := newShareTest(t)
	r, breaks := s.openRemote(t)
	created := mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "file", Flags: writable, Mode: 0o644})
	s.port.stop()
	done := make(chan *pb.FileCallResponse, 1)
	go func() {
		done <- r.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: created.GetHandle(), Data: []byte("later")})
	}()
	time.Sleep(2 * retryPause)
	s.port = s.cluster.serveAt(t, s.port.addr, s.hub, s.server)
	if resp := <-done; resp.GetErrno() != 0 {
		t.Fatalf("WRITE across the blip = %v", syscall.Errno(resp.GetErrno()))
	}
	if data, err := os.ReadFile(filepath.Join(s.folder, "file")); err != nil || string(data) != "later" {
		t.Errorf("the share's folder holds %q, %v; want the write made across the blip", data, err)
	}
	if r.problem() != nil || breaks.Load() != 0 {
		t.Errorf("after the blip, problem() = %v, with %d breaks; want none", r.problem(), breaks.Load())
	}
}

// A call whose connection fails after the node has run it, losing the
// answer, is sent again, and gets the answer the node gave: a rename over a
// file succeeds, and leaves the one file.
func TestRemoteShareRunsACallOnceAcrossALostAnswer(t *testing.T) {
	s := newShareTest(t)
	ran, stopped := make(chan struct{}), make(chan struct{})
	var first sync.Once
	s.port.stop()
	s.port = s.cluster.serveWith(t, s.port.addr, s.hub, s.server, onCall(t, pb.FileOp_FILE_OP_RENAME, func(w http.ResponseWriter, req *http.Request, next http.Handler) {
		lose := false
		first.Do(func() { lose = true })
		if !lose {
			next.ServeHTTP(w, req)
			return
		}
		next.ServeHTTP(httptest.NewRecorder(), req) // run, its answer kept from the caller
		close(ran)
		select {
		case <-req.Context().Done():
		case <-stopped:
		}
	}))
	for name, data := range map[string]string{"old": "old", "new": "new"} {
		if err := os.WriteFile(filepath.Join(s.folder, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r, breaks := s.openRemote(t)
	done := make(chan *pb.FileCallResponse, 1)
	go func() { done <- r.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RENAME, Path: "new", NewPath: "old"}) }()
	<-ran
	s.port.stop() // the connection, and the answer on it, are lost
	close(stopped)
	s.port = s.cluster.serveAt(t, s.port.addr, s.hub, s.server)
	if resp := <-done; resp.GetErrno() != 0 {
		t.Fatalf("RENAME across a lost answer = %v, want success", syscall.Errno(resp.GetErrno()))
	}
	entries, err := os.ReadDir(s.folder)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "old" {
		t.Errorf("the share's folder holds %v, want old alone", entries)
	}
	if data, err := os.ReadFile(filepath.Join(s.folder, "old")); err != nil || string(data) != "new" {
		t.Errorf("old holds %q, %v; want the file renamed over it", data, err)
	}
	if breaks.Load() != 0 {
		t.Errorf("the session broke %d times, want none", breaks.Load())
	}
}

// While one call runs on, the share's node holds the answers only of the
// calls this node awaits, and of the latest: each call names those awaited.
func TestRemoteShareTellsTheNodeTheCallsAwaited(t *testing.T) {
	s := newShareTest(t)
	r, _ := s.openRemote(t)
	open, finish := blockingOpen(t, s.folder)
	done := make(chan *pb.FileCallResponse, 1)
	go func() { done <- r.call(open) }()
	s.server.mu.Lock()
	sess := s.server.sessions[mediaID][s.a.id]
	s.server.mu.Unlock()
	waitRunning(t, sess, 1)
	for n := 2; n <= 20; n++ {
		mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: fmt.Sprintf("d%d", n), Mode: 0o755})
	}
	if got := held(sess); !slices.Equal(got, []uint64{1, 20}) {
		t.Errorf("with call 1 running, after call 20 the node holds %v, want [1 20]", got)
	}
	finish()
	if resp := <-done; resp.GetErrno() != 0 {
		t.Errorf("OPEN of the FIFO = %v", syscall.Errno(resp.GetErrno()))
	}
}

// A call the node takes long over, past any limit on a connection's quiet,
// succeeds, sent once: no timer cuts it off.
func TestRemoteShareWaitsForASlowCall(t *testing.T) {
	t.Parallel()
	const slow = 11 * time.Second
	s := newShareTest(t)
	var sent atomic.Int32
	s.port.stop()
	s.port = s.cluster.serveWith(t, s.port.addr, s.hub, s.server, onCall(t, pb.FileOp_FILE_OP_FSYNC, func(w http.ResponseWriter, req *http.Request, next http.Handler) {
		sent.Add(1)
		time.Sleep(slow)
		next.ServeHTTP(w, req)
	}))
	r, breaks := s.openRemote(t)
	created := mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "file", Flags: writable, Mode: 0o644})
	start := time.Now()
	mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: created.GetHandle()})
	if took := time.Since(start); took < slow {
		t.Errorf("FSYNC answered after %v, before the node had run it", took)
	}
	if sent.Load() != 1 || breaks.Load() != 0 {
		t.Errorf("FSYNC was sent %d times, and the session broke %d times; want once, and never", sent.Load(), breaks.Load())
	}
}

// A long call that sees two blips, the node answering between them, waits
// out each: its retries run for retryFor from the first failure after the
// node last answered, not from its first failure.
func TestRemoteShareRenewsItsRetriesOnceTheNodeAnswers(t *testing.T) {
	s := newShareTest(t)
	held, release := make(chan struct{}, 8), make(chan struct{})
	hold := onCall(t, pb.FileOp_FILE_OP_FSYNC, func(w http.ResponseWriter, req *http.Request, next http.Handler) {
		held <- struct{}{}
		select {
		case <-release:
			next.ServeHTTP(w, req)
		case <-req.Context().Done():
		}
	})
	blip := func() {
		s.port.stop()
		s.port = s.cluster.serveWith(t, s.port.addr, s.hub, s.server, hold)
	}
	blip()
	r, breaks := s.openRemote(t)
	r.retryFor = 2 * retryPause
	created := mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "file", Flags: writable, Mode: 0o644})
	done := make(chan *pb.FileCallResponse, 1)
	go func() { done <- r.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_FSYNC, Handle: created.GetHandle()}) }()
	// sent waits for the node to hold the call, sent once more.
	sent := func(what string) {
		t.Helper()
		select {
		case <-held:
		case resp := <-done:
			t.Fatalf("FSYNC %s = %v, want it sent again", what, syscall.Errno(resp.GetErrno()))
		}
	}
	sent("at first")
	start := time.Now()
	blip()
	mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."}) // the node answers
	sent("after the first blip")
	time.Sleep(r.retryFor - time.Since(start) + retryPause/2)
	blip()
	sent("after the second blip")
	close(release)
	if resp := <-done; resp.GetErrno() != 0 {
		t.Fatalf("FSYNC across two blips = %v, want success", syscall.Errno(resp.GetErrno()))
	}
	if breaks.Load() != 0 {
		t.Errorf("the session broke %d times, want none", breaks.Load())
	}
}

// A node that comes back having lost the session, as one restarted, breaks
// it: the call fails with EIO, and the share is to be mounted afresh.
func TestRemoteShareBreaksOnANodeRestarted(t *testing.T) {
	s := newShareTest(t)
	r, breaks := s.openRemote(t)
	s.port.stop()
	restarted := s.newServer()
	restarted.SetView(ShareView{mediaID: {Folder: s.folder, Callers: []uuid.UUID{s.a.id}}})
	s.port = s.cluster.serveAt(t, s.port.addr, s.hub, restarted)
	if resp := r.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."}); syscall.Errno(resp.GetErrno()) != syscall.EIO {
		t.Fatalf("LSTAT on a node restarted = %v, want EIO", syscall.Errno(resp.GetErrno()))
	}
	if got := r.problem(); got == nil || got.Error() != "lost the connection to hub1" || breaks.Load() != 1 {
		t.Errorf("problem() = %v, with %d breaks; want \"lost the connection to hub1\", once", got, breaks.Load())
	}
}

// A node that stays away past the retries breaks the session, which says
// the node is offline; a call made after fails at once.
func TestRemoteShareBreaksOnANodeAway(t *testing.T) {
	s := newShareTest(t)
	r, breaks := s.openRemote(t)
	r.retryFor = 3 * retryPause
	s.port.stop()
	if resp := r.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."}); syscall.Errno(resp.GetErrno()) != syscall.EIO {
		t.Fatalf("LSTAT with the node away = %v, want EIO", syscall.Errno(resp.GetErrno()))
	}
	if got := r.problem(); got == nil || got.Error() != "hub1 is offline" || breaks.Load() != 1 {
		t.Errorf("problem() = %v, with %d breaks; want \"hub1 is offline\", once", got, breaks.Load())
	}
	start := time.Now()
	if resp := r.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."}); syscall.Errno(resp.GetErrno()) != syscall.EIO || time.Since(start) > retryPause {
		t.Errorf("LSTAT once broken = %v after %v, want EIO at once", syscall.Errno(resp.GetErrno()), time.Since(start))
	}
}

// Closing a share whose session works has its node end the session.
func TestRemoteShareCloseEndsTheSession(t *testing.T) {
	s := newShareTest(t)
	r, _ := s.openRemote(t)
	if err := r.close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the node ends the session", func() bool {
		s.server.mu.Lock()
		defer s.server.mu.Unlock()
		return s.server.sessions[mediaID][s.a.id] == nil
	})
}

// Closing the share ends a call that waits for its node, with EIO.
func TestRemoteShareCloseEndsCalls(t *testing.T) {
	s := newShareTest(t)
	r, breaks := s.openRemote(t)
	s.port.stop()
	done := make(chan *pb.FileCallResponse, 1)
	go func() { done <- r.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."}) }()
	time.Sleep(retryPause)
	if err := r.close(); err != nil {
		t.Fatal(err)
	}
	select {
	case resp := <-done:
		if syscall.Errno(resp.GetErrno()) != syscall.EIO {
			t.Errorf("a call ended by close = %v, want EIO", syscall.Errno(resp.GetErrno()))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("close didn't end a call waiting for the node")
	}
	if breaks.Load() != 0 {
		t.Errorf("close broke the session %d times, want none", breaks.Load())
	}
}
