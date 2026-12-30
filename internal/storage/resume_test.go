package storage

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// media is the view of a server that serves Media as newShareTest's first
// one does.
func (s *shareTest) media() ShareView {
	return ShareView{mediaID: {Folder: s.folder, Callers: []uuid.UUID{s.a.id}}}
}

// die stops hub1's server, as its process dies: its port closes, and then
// every file it has open. It returns once its clients have had time to learn
// that their connections ended: a call sent over one may have run, and fails
// if it can't be repeated.
func (s *shareTest) die() {
	s.port.stop()
	s.server.SetView(nil)
	time.Sleep(retryPause / 2)
}

// restart replaces hub1's server by a new one, which serves view, as its
// process starts again.
func (s *shareTest) restart(t *testing.T, view ShareView) {
	t.Helper()
	s.die()
	s.start(t, view)
}

// start serves view from a new server of hub1's.
func (s *shareTest) start(t *testing.T, view ShareView) {
	t.Helper()
	s.server = s.newServer()
	s.server.SetView(view)
	s.port = s.cluster.serveAt(t, s.port.addr, s.hub, s.server)
}

// create creates the file at path through r with flags, and returns its
// handle.
func create(t *testing.T, r fileServer, path string, flags *pb.FileOpenFlags) uint64 {
	t.Helper()
	return mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: path, Flags: flags, Mode: 0o644}).GetHandle()
}

// writeAt is a WRITE of data at offset in the file under handle fh.
func writeAt(fh uint64, offset int64, data string) *pb.FileCallRequest {
	return &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Offset: offset, Data: []byte(data)}
}

// wantErrno fails the test unless req in r fails with want, or succeeds for
// 0.
func wantErrno(t *testing.T, r fileServer, what string, req *pb.FileCallRequest, want syscall.Errno) {
	t.Helper()
	if got := syscall.Errno(r.call(req).GetErrno()); got != want {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

// wantWorking fails the test unless the share r has never broken.
func wantWorking(t *testing.T, r *remoteShare, breaks *atomic.Int32) {
	t.Helper()
	if r.problem() != nil || breaks.Load() != 0 {
		t.Errorf("problem() = %v, with %d breaks; want none", r.problem(), breaks.Load())
	}
}

// wantBroken fails the test unless r broke once, saying words.
func wantBroken(t *testing.T, r *remoteShare, breaks *atomic.Int32, words string) {
	t.Helper()
	if got := r.problem(); got == nil || got.Error() != words || breaks.Load() != 1 {
		t.Errorf("problem() = %v, with %d breaks; want %q, once", got, breaks.Load(), words)
	}
}

// A file open as its server restarts is written and read on under the same
// handle.
func TestResumeReadsAndWrites(t *testing.T) {
	s := newShareTest(t)
	r, breaks := s.openRemote(t)
	fh := create(t, r, "file", writable)
	mustCall(t, r, writeAt(fh, 0, "one "))
	s.restart(t, s.media())
	mustCall(t, r, writeAt(fh, 4, "two"))
	if got := mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_READ, Handle: fh, Size: 64}); string(got.GetData()) != "one two" {
		t.Errorf("READ across the restart = %q, want both writes", got.GetData())
	}
	mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: fh})
	wantErrno(t, r, "a READ of the file released", &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_READ, Handle: fh, Size: 1}, syscall.EIO)
	if n := len(r.files.open); n != 0 {
		t.Errorf("the share keeps %d files open after the release, want none", n)
	}
	wantWorking(t, r, breaks)
}

// A file renamed while open, and then moved with the folder that holds it,
// is opened again where it is now.
func TestResumeFollowsRenames(t *testing.T) {
	s := newShareTest(t)
	r, breaks := s.openRemote(t)
	mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_MKDIR, Path: "a", Mode: 0o755})
	fh := create(t, r, "a/draft", writable)
	beside := create(t, r, "a.txt", writable) // not in a, though its name begins so
	mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RENAME, Path: "a/draft", NewPath: "a/final"})
	mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RENAME, Path: "a", NewPath: "b"})
	s.restart(t, s.media())
	mustCall(t, r, writeAt(fh, 0, "moved"))
	mustCall(t, r, writeAt(beside, 0, "beside"))
	wantInFolder(t, s.folder, "b/final", "moved")
	wantInFolder(t, s.folder, "a.txt", "beside")
	wantWorking(t, r, breaks)
}

// A file opened again keeps its access, append, sync and dsync flags, and
// is never created, truncated or opened exclusively.
func TestResumeKeepsFlags(t *testing.T) {
	s := newShareTest(t)
	r, _ := s.openRemote(t)
	appended := create(t, r, "log", &pb.FileOpenFlags{Write: true, Append: true, Truncate: true, Exclusive: true})
	synced := create(t, r, "db", &pb.FileOpenFlags{Write: true, Sync: true, Truncate: true})
	dsynced := create(t, r, "wal", &pb.FileOpenFlags{Write: true, Dsync: true})
	read := mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: "db", Flags: &pb.FileOpenFlags{}}).GetHandle()
	mustCall(t, r, writeAt(appended, 0, "one "))
	mustCall(t, r, writeAt(synced, 0, "kept"))
	s.restart(t, s.media())
	mustCall(t, r, writeAt(appended, 0, "two"))
	wantInFolder(t, s.folder, "log", "one two")
	wantInFolder(t, s.folder, "db", "kept")

	s.server.mu.Lock()
	files := s.server.sessions[mediaID][s.a.id].files.(*folder).files
	s.server.mu.Unlock()
	for name, tc := range map[string]struct {
		fh   uint64
		want int
	}{
		"append": {appended, os.O_RDWR | os.O_APPEND},
		"sync":   {synced, os.O_RDWR | os.O_SYNC},
		"dsync":  {dsynced, os.O_RDWR | syscall.O_DSYNC},
		"read":   {read, os.O_RDONLY},
	} {
		file, err := files.get(r.files.open[tc.fh].handle)
		if err != nil {
			t.Fatalf("%s: the server has no such file: %v", name, err)
		}
		flags, err := fdFlags(file.File)
		if err != nil {
			t.Fatal(err)
		}
		if mask := syscall.O_ACCMODE | os.O_APPEND | os.O_SYNC | syscall.O_DSYNC; flags&mask != tc.want {
			t.Errorf("the %s handle is open with flags %#x, want %#x", name, flags&mask, tc.want)
		}
	}
}

// fdFlags returns the flags f is open with, as the kernel has them.
func fdFlags(f *os.File) (int, error) {
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETFL, 0)
	if errno != 0 {
		return 0, errno
	}
	return int(flags), nil
}

// A file deleted, or replaced, while it was open, through the share or from
// elsewhere, is lost as the server restarts: its handle alone fails.
func TestResumeDeletedOrReplaced(t *testing.T) {
	for what, change := range map[string]func(t *testing.T, r fileServer, folder string){
		"deleted through the share": func(t *testing.T, r fileServer, _ string) {
			mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_REMOVE, Path: "gone"})
			// Another file takes the name: never the one opened again,
			// whatever its inode number.
			create(t, r, "gone", writable)
		},
		"replaced through the share": func(t *testing.T, r fileServer, _ string) {
			create(t, r, "new", writable)
			mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RENAME, Path: "new", NewPath: "gone"})
		},
		"deleted from elsewhere": func(t *testing.T, _ fileServer, folder string) {
			if err := os.Remove(filepath.Join(folder, "gone")); err != nil {
				t.Fatal(err)
			}
		},
		"replaced from elsewhere": func(t *testing.T, _ fileServer, folder string) {
			if err := os.WriteFile(filepath.Join(folder, "other"), []byte("other"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(folder, "other"), filepath.Join(folder, "gone")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(what, func(t *testing.T) {
			s := newShareTest(t)
			r, breaks := s.openRemote(t)
			gone, kept := create(t, r, "gone", writable), create(t, r, "kept", writable)
			change(t, r, s.folder)
			s.restart(t, s.media())
			wantErrno(t, r, "a WRITE to the file "+what, writeAt(gone, 0, "lost"), syscall.EIO)
			wantErrno(t, r, "a RELEASE of it", &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: gone}, syscall.EIO)
			mustCall(t, r, writeAt(kept, 0, "kept"))
			wantInFolder(t, s.folder, "kept", "kept")
			if data, err := os.ReadFile(filepath.Join(s.folder, "gone")); err == nil && string(data) == "lost" {
				t.Error("the write reached the file that took its place")
			}
			wantWorking(t, r, breaks)
		})
	}
}

// A file made read only, written through the handle that made it, as git
// makes its objects, can't be opened again to write: that handle alone
// fails.
func TestResumeReadOnlyMode(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root opens a read-only file to write")
	}
	s := newShareTest(t)
	r, breaks := s.openRemote(t)
	object := mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "object", Flags: writable, Mode: 0o444}).GetHandle()
	kept := create(t, r, "kept", writable)
	mustCall(t, r, writeAt(object, 0, "written"))
	s.restart(t, s.media())
	wantErrno(t, r, "a WRITE to the read-only file", writeAt(object, 0, "lost"), syscall.EIO)
	mustCall(t, r, writeAt(kept, 0, "kept"))
	wantInFolder(t, s.folder, "object", "written")
	wantWorking(t, r, breaks)
}

// A server that comes back serving another folder, or the same one read
// only, or having booted since, breaks the share, once.
func TestResumeOtherFolderBreaks(t *testing.T) {
	for what, restart := range map[string]func(t *testing.T, s *shareTest){
		"another folder": func(t *testing.T, s *shareTest) {
			view := s.media()
			view[mediaID] = ServedShare{Folder: t.TempDir(), Callers: view[mediaID].Callers}
			s.restart(t, view)
		},
		"read only": func(t *testing.T, s *shareTest) {
			view := s.media()
			view[mediaID] = ServedShare{Folder: s.folder, ReadOnly: true, Callers: view[mediaID].Callers}
			s.restart(t, view)
		},
		"another boot": func(t *testing.T, s *shareTest) {
			s.die()
			s.server = s.newServer()
			s.server.bootID = func() (string, error) { return "another boot", nil }
			s.server.SetView(s.media())
			s.port = s.cluster.serveAt(t, s.port.addr, s.hub, s.server)
		},
	} {
		t.Run(what, func(t *testing.T) {
			s := newShareTest(t)
			r, breaks := s.openRemote(t)
			fh := create(t, r, "file", writable)
			restart(t, s)
			wantErrno(t, r, "a WRITE", writeAt(fh, 0, "lost"), syscall.EIO)
			wantErrno(t, r, "a call after", &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."}, syscall.EIO)
			wantBroken(t, r, breaks, "lost the connection to hub1")
			eventually(t, "the session opened is ended", func() bool {
				s.server.mu.Lock()
				defer s.server.mu.Unlock()
				return len(s.server.sessions) == 0
			})
		})
	}
}

// A Cluster folder's session is resumed with the copy in charge opened
// anew, at the same generation; one of another breaks the share.
func TestResumeClusterFolder(t *testing.T) {
	s := newShareTest(t)
	open := func(generation uint64) (*CopyInCharge, ShareView) {
		t.Helper()
		if err := os.MkdirAll(nodefiles.ClusterFoldersDir(s.hub.dir, "app1"), 0o700); err != nil {
			t.Fatal(err)
		}
		c, err := OpenCopyInCharge(s.hub.dir, "app1", "/data", &pb.StorageClusterFolder{Generation: generation, OwnerId: s.hub.id.String()},
			s.hub.h3Client(), context.Background(), clock.Real(), slog.New(slog.DiscardHandler), func() {})
		if err != nil {
			t.Fatal(err)
		}
		return c, ShareView{mediaID: {Cluster: c, Callers: []uuid.UUID{s.a.id}}}
	}
	replace := func(old *CopyInCharge, generation uint64) *CopyInCharge {
		t.Helper()
		s.die()
		if old != nil {
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
		}
		c, view := open(generation)
		s.start(t, view)
		return c
	}
	c := replace(nil, 1)
	r, breaks := s.openRemote(t)
	fh := create(t, r, "log", &pb.FileOpenFlags{Write: true, Append: true})
	mustCall(t, r, writeAt(fh, 0, "one "))
	c = replace(c, 1)
	mustCall(t, r, writeAt(fh, 0, "two"))
	wantInFolder(t, nodefiles.ClusterFolder(s.hub.dir, "app1", "/data"), "log", "one two")
	wantWorking(t, r, breaks)

	c = replace(c, 2)
	wantErrno(t, r, "a WRITE at another generation", writeAt(fh, 0, "lost"), syscall.EIO)
	wantBroken(t, r, breaks, "lost the connection to hub1")
	s.die()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}

// loseAnswer has hub1's server run the next call of op, and lose its
// answer: once the call has run, ran is closed, and it waits until the
// server's port stops.
func (s *shareTest) loseAnswer(t *testing.T, op pb.FileOp) (ran chan struct{}) {
	t.Helper()
	ran = make(chan struct{})
	var once sync.Once
	s.port.stop()
	s.port = s.cluster.serveWith(t, s.port.addr, s.hub, s.server, onCall(t, op, func(_ http.ResponseWriter, req *http.Request, next http.Handler) {
		next.ServeHTTP(httptest.NewRecorder(), req)
		once.Do(func() { close(ran) })
		<-req.Context().Done()
	}))
	return ran
}

// A call that changes the folder, whose answer is lost with the server that
// ran it, may have run: it fails, and isn't sent to the next server. One
// that may be repeated is sent again.
func TestUnknownCallGetsEIO(t *testing.T) {
	for what, tc := range map[string]struct {
		req  func(plain, appended uint64) *pb.FileCallRequest
		want syscall.Errno
	}{
		"a rename": {func(_, _ uint64) *pb.FileCallRequest {
			return &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RENAME, Path: "old", NewPath: "new"}
		}, syscall.EIO},
		"an append": {func(_, appended uint64) *pb.FileCallRequest { return writeAt(appended, 0, "once") }, syscall.EIO},
		"a write":   {func(plain, _ uint64) *pb.FileCallRequest { return writeAt(plain, 0, "once") }, 0},
		"a read": {func(plain, _ uint64) *pb.FileCallRequest {
			return &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_READ, Handle: plain, Size: 4}
		}, 0},
		"an open": {func(_, _ uint64) *pb.FileCallRequest {
			return &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: "old", Flags: writable}
		}, 0},
	} {
		t.Run(what, func(t *testing.T) {
			s := newShareTest(t)
			r, breaks := s.openRemote(t)
			create(t, r, "old", writable)
			plain, appended := create(t, r, "plain", writable), create(t, r, "log", &pb.FileOpenFlags{Write: true, Append: true})
			req := tc.req(plain, appended)
			ran := s.loseAnswer(t, req.GetOp())
			done := make(chan *pb.FileCallResponse, 1)
			go func() { done <- r.call(req) }()
			<-ran
			s.restart(t, s.media())
			if got := syscall.Errno((<-done).GetErrno()); got != tc.want {
				t.Errorf("%s whose answer was lost = %v, want %v", what, got, tc.want)
			}
			s.wantLogged(t, tc.want == 0, "a call that may have run fails", "op="+req.GetOp().String(), "no notice")
			if req.GetHandle() == appended {
				wantInFolder(t, s.folder, "log", "once")
			}
			mustCall(t, r, writeAt(plain, 0, "after"))
			wantWorking(t, r, breaks)
		})
	}
}

// A call made once the server's death is known, before the next one is there
// or after, is run once by that one.
func TestUnsentCallRunsOnce(t *testing.T) {
	for _, away := range []time.Duration{0, 2 * retryPause} {
		t.Run("away for "+away.String(), func(t *testing.T) {
			s := newShareTest(t)
			r, breaks := s.openRemote(t)
			mustCall(t, r, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."})
			s.die()
			if away == 0 {
				s.start(t, s.media())
			}
			done := make(chan *pb.FileCallResponse, 1)
			go func() {
				done <- r.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "file", Flags: &pb.FileOpenFlags{Write: true, Exclusive: true}, Mode: 0o644})
			}()
			if away != 0 {
				time.Sleep(away)
				s.start(t, s.media())
			}
			resp := <-done
			if resp.GetErrno() != 0 {
				t.Fatalf("an exclusive CREATE never sent to the server that died = %v, want success", syscall.Errno(resp.GetErrno()))
			}
			mustCall(t, r, writeAt(resp.GetHandle(), 0, "data"))
			wantInFolder(t, s.folder, "file", "data")
			wantWorking(t, r, breaks)
		})
	}
}

// Calls made as the server restarts all resume over one session.
func TestResumeOnceForEveryCall(t *testing.T) {
	s := newShareTest(t)
	r, breaks := s.openRemote(t)
	var handles []uint64
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		handles = append(handles, create(t, r, name, writable))
	}
	s.restart(t, s.media())
	var calls sync.WaitGroup
	for _, fh := range handles {
		calls.Go(func() { wantErrno(t, r, "a WRITE", writeAt(fh, 0, "data"), 0) })
	}
	calls.Wait()
	s.server.mu.Lock()
	sess := s.server.sessions[mediaID][s.a.id]
	s.server.mu.Unlock()
	if n := len(sess.files.(*folder).files.takeAll()); n != len(handles) {
		t.Errorf("the new session has %d files open, want each opened again once, %d", n, len(handles))
	}
	wantWorking(t, r, breaks)
}

// A server that loses its sessions again, as the files are opened in the new
// one, is followed into another.
func TestResumeAgainAsItResumes(t *testing.T) {
	s := newShareTest(t)
	r, breaks := s.openRemote(t)
	handles := []uint64{create(t, r, "a", writable), create(t, r, "b", writable)}
	s.die()
	s.server = s.newServer()
	s.server.SetView(s.media())
	var opens atomic.Int32
	s.port = s.cluster.serveWith(t, s.port.addr, s.hub, s.server, onCall(t, pb.FileOp_FILE_OP_OPEN, func(w http.ResponseWriter, req *http.Request, next http.Handler) {
		if opens.Add(1) == 2 { // one file is open again, and the other isn't
			s.server.SetView(nil)
			s.server.SetView(s.media())
		}
		next.ServeHTTP(w, req)
	}))
	for _, fh := range handles {
		mustCall(t, r, writeAt(fh, 0, "data"))
	}
	wantInFolder(t, s.folder, "a", "data")
	wantInFolder(t, s.folder, "b", "data")
	wantWorking(t, r, breaks)
}

// A server that has yet to read the cluster's records, or whose services
// don't answer yet, is waited for; one that never gets ready breaks the
// share after the limit for one not ready, and one that never comes back
// after the shorter one for no answer.
func TestResumeWaitsNotFound(t *testing.T) {
	unavailable := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":"unavailable","message":"not yet"}`))
		})
	}
	for what, tc := range map[string]struct {
		view func(s *shareTest) ShareView
		wrap func(http.Handler) http.Handler
	}{
		"no records": {func(*shareTest) ShareView { return nil }, identityWrap},
		"no assignment": {func(s *shareTest) ShareView {
			return ShareView{mediaID: {Folder: s.folder, Callers: []uuid.UUID{s.b.id}}}
		}, identityWrap},
		"no services": {(*shareTest).media, unavailable},
	} {
		// begin has the server restart, not ready, under a WRITE, and
		// returns the share and the WRITE's answer.
		begin := func(t *testing.T, notReadyFor time.Duration) (*shareTest, *remoteShare, *atomic.Int32, chan *pb.FileCallResponse) {
			s := newShareTest(t)
			r, breaks := s.openRemote(t)
			// Shorter than the wait: an answer, though not ready, is one.
			r.noAnswerFor, r.notReadyFor = 2*retryPause, notReadyFor
			fh := create(t, r, "file", writable)
			s.die()
			s.server = s.newServer()
			s.server.SetView(tc.view(s))
			s.port = s.cluster.serveWith(t, s.port.addr, s.hub, s.server, tc.wrap)
			done := make(chan *pb.FileCallResponse, 1)
			go func() { done <- r.call(writeAt(fh, 0, "data")) }()
			return s, r, breaks, done
		}
		t.Run(what+" at first", func(t *testing.T) {
			t.Parallel()
			s, r, breaks, done := begin(t, time.Minute)
			time.Sleep(4 * retryPause)
			s.port.stop()
			s.server.SetView(s.media())
			s.port = s.cluster.serveAt(t, s.port.addr, s.hub, s.server)
			if resp := <-done; resp.GetErrno() != 0 {
				t.Fatalf("WRITE = %v, want it to wait until the server is ready", syscall.Errno(resp.GetErrno()))
			}
			wantInFolder(t, s.folder, "file", "data")
			wantWorking(t, r, breaks)
		})
		t.Run(what+" ever", func(t *testing.T) {
			t.Parallel()
			_, r, breaks, done := begin(t, 4*retryPause)
			start := time.Now()
			if resp := <-done; syscall.Errno(resp.GetErrno()) != syscall.EIO {
				t.Fatalf("WRITE = %v, want EIO", syscall.Errno(resp.GetErrno()))
			}
			if took := time.Since(start); took < 3*retryPause {
				t.Errorf("the share gave up after %v, before its limit", took)
			}
			if r.problem() == nil || breaks.Load() != 1 {
				t.Errorf("problem() = %v, with %d breaks; want one", r.problem(), breaks.Load())
			}
		})
	}
	t.Run("no server", func(t *testing.T) {
		t.Parallel()
		s := newShareTest(t)
		r, breaks := s.openRemote(t)
		r.noAnswerFor, r.notReadyFor = 2*retryPause, time.Minute
		fh := create(t, r, "file", writable)
		// Its session is found gone first, and then the server.
		s.restart(t, nil)
		done := make(chan *pb.FileCallResponse, 1)
		go func() { done <- r.call(writeAt(fh, 0, "data")) }()
		time.Sleep(retryPause)
		s.port.stop()
		if resp := <-done; syscall.Errno(resp.GetErrno()) != syscall.EIO {
			t.Fatalf("WRITE = %v, want EIO", syscall.Errno(resp.GetErrno()))
		}
		wantBroken(t, r, breaks, "hub1 is offline")
	})
}

// A share's folder that can't be used any more, as the server restarts,
// breaks the share at once, saying why.
func TestResumeRefusedFolderBreaks(t *testing.T) {
	s := newShareTest(t)
	r, breaks := s.openRemote(t)
	s.die()
	if err := os.RemoveAll(s.folder); err != nil {
		t.Fatal(err)
	}
	s.start(t, s.media())
	wantErrno(t, r, "LSTAT", &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."}, syscall.EIO)
	wantBroken(t, r, breaks, "no such folder on hub1")
}

// A share no longer wanted, as one whose Cluster folder moved to another
// copy in charge, isn't resumed: its calls fail at once, whether its session
// ended before or after, so that its containers stop.
func TestShareLeftIsNotResumed(t *testing.T) {
	lstat := &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."}
	t.Run("before its session ends", func(t *testing.T) {
		s := newShareTest(t)
		r, breaks := s.openRemote(t)
		r.leave()
		mustCall(t, r, lstat) // its containers go on until they have stopped
		s.server.SetView(nil)
		wantErrno(t, r, "LSTAT", lstat, syscall.EIO)
		wantBroken(t, r, breaks, "lost the connection to hub1")
	})
	t.Run("as it resumes", func(t *testing.T) {
		s := newShareTest(t)
		r, breaks := s.openRemote(t)
		s.server.SetView(nil)
		done := make(chan *pb.FileCallResponse, 1)
		go func() { done <- r.call(lstat) }()
		time.Sleep(retryPause / 2)
		r.leave()
		if resp := <-done; syscall.Errno(resp.GetErrno()) != syscall.EIO {
			t.Errorf("LSTAT = %v, want EIO", syscall.Errno(resp.GetErrno()))
		}
		wantBroken(t, r, breaks, "lost the connection to hub1")
	})
}

// OPEN and CREATE answer the same identity for the same file, and another
// for another; a file system that tells none has its files open all the
// same.
func TestOpenAnswersTheFileItself(t *testing.T) {
	f, _ := testFolder(t, 1)
	open := func(op pb.FileOp, path string) []byte {
		return mustCall(t, f, &pb.FileCallRequest{Op: op, Path: path, Flags: writable, Mode: 0o644}).GetFileId()
	}
	created, opened := open(pb.FileOp_FILE_OP_CREATE, "file"), open(pb.FileOp_FILE_OP_OPEN, "file")
	if len(created) == 0 || !bytes.Equal(created, opened) {
		t.Errorf("CREATE and OPEN answer the identities %x and %x, want one", created, opened)
	}
	if other := open(pb.FileOp_FILE_OP_CREATE, "other"); bytes.Equal(other, created) {
		t.Errorf("two files have the identity %x", other)
	}
}

// A new file that takes the path and the inode number of one deleted while
// it was open, once the server has died, isn't the one opened again.
func TestResumeReusedInode(t *testing.T) {
	s := newShareTest(t)
	r, breaks := s.openRemote(t)
	fh := create(t, r, "file", writable)
	path := filepath.Join(s.folder, "file")
	inode := func() uint64 {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return attrOf(info).GetIno()
	}
	was := inode()
	s.die()
	reused := false
	for range 100 {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("new"), 0o644); err != nil {
			t.Fatal(err)
		}
		if reused = inode() == was; reused {
			break
		}
	}
	if !reused {
		t.Skip("this file system gives a new file no inode number used before")
	}
	s.start(t, s.media())
	wantErrno(t, r, "a WRITE to the file deleted", writeAt(fh, 0, "lost"), syscall.EIO)
	wantInFolder(t, s.folder, "file", "new")
	wantWorking(t, r, breaks)
}

// A file at the same path, of the same device and inode number, is the one
// that was open only if its identity is too, and one with none never is:
// that handle alone fails.
func TestResumeOtherIdentity(t *testing.T) {
	s := newShareTest(t)
	r, breaks := s.openRemote(t)
	other, none, kept := create(t, r, "other", writable), create(t, r, "none", writable), create(t, r, "kept", writable)
	r.files.open[other].id[len(r.files.open[other].id)-1] ^= 1 // as of an earlier file of the same number
	r.files.open[none].id = nil
	s.restart(t, s.media())
	wantErrno(t, r, "a WRITE to a file of another identity", writeAt(other, 0, "lost"), syscall.EIO)
	wantErrno(t, r, "a WRITE to a file with none", writeAt(none, 0, "lost"), syscall.EIO)
	mustCall(t, r, writeAt(kept, 0, "kept"))
	wantInFolder(t, s.folder, "other", "")
	wantWorking(t, r, breaks)
	if (&openedFile{}).is(nil) {
		t.Error("two files with no identity are taken for the same")
	}
}

// A changing call that a node, answering, had no connection to pass on to
// its services over never ran, and is run once they are back. One it had
// passed on may have, whatever became of its later sends, and fails.
func TestCallNotPassedOnRunsOnce(t *testing.T) {
	refuse := func(err *connect.Error) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			_ = connecthttp.NewErrorWriter().Write(w, req, err)
		})
	}
	notSent := refuse(CallNotSent(errors.New("the services are down")))
	cut := refuse(connect.NewError(connect.CodeUnavailable, "the services went away"))
	for what, tc := range map[string]struct {
		first http.Handler // what the first send meets; the rest meet notSent
		want  syscall.Errno
	}{
		"never passed on":    {notSent, 0},
		"passed on at first": {cut, syscall.EIO},
	} {
		t.Run(what, func(t *testing.T) {
			s := newShareTest(t)
			r, breaks := s.openRemote(t)
			s.die()
			s.server = s.newServer()
			s.server.SetView(s.media())
			var sends atomic.Int32
			var back atomic.Bool // the services are, having lost the session
			s.port = s.cluster.serveWith(t, s.port.addr, s.hub, s.server, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Path != pbconnect.ShareServiceCallProcedure {
						next.ServeHTTP(w, req)
						return
					}
					switch first := sends.Add(1) == 1; {
					case back.Load():
						next.ServeHTTP(w, req)
					case first:
						tc.first.ServeHTTP(w, req)
					default:
						notSent.ServeHTTP(w, req)
					}
				})
			})
			done := make(chan *pb.FileCallResponse, 1)
			go func() {
				done <- r.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: "file", Flags: &pb.FileOpenFlags{Write: true, Exclusive: true}, Mode: 0o644})
			}()
			eventually(t, "the CREATE is sent twice", func() bool { return sends.Load() >= 2 })
			back.Store(true)
			if got := syscall.Errno((<-done).GetErrno()); got != tc.want {
				t.Errorf("CREATE %s = %v, want %v", what, got, tc.want)
			}
			wantWorking(t, r, breaks)
		})
	}
}

// A server that can't tell the machine's boot opens no session.
func TestOpenNeedsTheBootID(t *testing.T) {
	s := newShareTest(t)
	s.server.bootID = func() (string, error) { return "", os.ErrNotExist }
	client, ctx := s.client(t, s.a)
	_, err := client.Open(ctx, &pb.ShareServiceOpenRequest{ShareId: mediaID})
	wantCode(t, "Open with no boot ID", err, connect.CodeInternal)
}
