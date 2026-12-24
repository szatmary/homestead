package storage

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/logtest"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/transport"
)

// mediaID is the ID of the share the tests serve, Media.
const mediaID = "7d0c35f4-1b1e-4a8e-9a43-6f6f3c1d2b5a"

// shareTest is node hub1 serving share Media, a folder of its own, over
// HTTP/3, to node a: node b may not call it. Node b may lead, and so have
// hub1 check a folder; a may not.
type shareTest struct {
	cluster  *testCluster
	hub      *testNode
	a, b     *testNode
	server   *ShareServer
	port     *testPort
	folder   string
	nodeName string
	numbered atomic.Uint64 // the number of the last call made
	lines    logtest.Lines // what hub1's servers log, and the shares opened with openRemote
}

// wantLogged fails the test unless one line logged since the last look holds
// each of parts, or none does, with none set.
func (s *shareTest) wantLogged(t *testing.T, none bool, parts ...string) {
	t.Helper()
	lines := s.lines.Take()
	n := 0
	for _, line := range lines {
		if !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(line, p) }) {
			n++
		}
	}
	if want := map[bool]int{false: 1, true: 0}[none]; n != want {
		t.Errorf("logged %q, of which %d hold %q; want %d", lines, n, parts, want)
	}
}

func newShareTest(t *testing.T) *shareTest {
	t.Helper()
	c := newTestCluster(t)
	s := &shareTest{cluster: c, hub: c.node(t), a: c.node(t), b: c.node(t), folder: filepath.Join(t.TempDir(), "media"), nodeName: "hub1"}
	if err := os.Mkdir(s.folder, 0o755); err != nil {
		t.Fatal(err)
	}
	s.server = s.newServer()
	s.server.SetView(ShareView{mediaID: {Folder: s.folder, Callers: []uuid.UUID{s.a.id}}})
	s.port = c.serve(t, s.hub, s.server)
	return s
}

// newServer returns hub1's ShareService, as hub1 makes it as it starts.
func (s *shareTest) newServer() *ShareServer {
	return NewShareServer(nodefiles.OwnDirs(s.hub.dir), func(node uuid.UUID) bool { return node == s.b.id }, slog.New(&s.lines))
}

// client is node n's client of hub1's ShareService, and a context for its
// calls.
func (s *shareTest) client(t *testing.T, n *testNode) (pbconnect.ShareServiceClient, context.Context) {
	return NewShareClient(n.h3Client(), "https://"+s.port.addr), transport.WithPeer(t.Context(), s.hub.id)
}

// open opens node n's session of Media.
func (s *shareTest) open(t *testing.T, n *testNode) string {
	t.Helper()
	client, ctx := s.client(t, n)
	resp, err := client.Open(ctx, &pb.ShareServiceOpenRequest{ShareId: mediaID})
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetSession()
}

// call runs req as node n in its session of Media, numbered after the
// last.
func (s *shareTest) call(t *testing.T, n *testNode, session string, req *pb.FileCallRequest) (*pb.FileCallResponse, error) {
	t.Helper()
	return s.callNumbered(t, n, &pb.ShareServiceCallRequest{ShareId: mediaID, Session: session, Call: req, Number: s.numbered.Add(1)})
}

// callNumbered sends req, a call numbered as it says, as node n.
func (s *shareTest) callNumbered(t *testing.T, n *testNode, req *pb.ShareServiceCallRequest) (*pb.FileCallResponse, error) {
	t.Helper()
	client, ctx := s.client(t, n)
	resp, err := client.Call(ctx, req)
	return resp.GetResult(), err
}

// create creates file in Media as node n, in its session, open to write,
// and returns its handle.
func (s *shareTest) create(t *testing.T, n *testNode, session, file string) uint64 {
	t.Helper()
	resp, err := s.call(t, n, session, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_CREATE, Path: file, Flags: writable, Mode: 0o644})
	if err != nil || resp.GetErrno() != 0 {
		t.Fatalf("CREATE = %v, %v", resp, err)
	}
	return resp.GetHandle()
}

// A node assigned a container that uses the share reads and writes its
// folder; any other is refused, as is a share this node doesn't keep.
func TestShareServerServesItsCallers(t *testing.T) {
	s := newShareTest(t)
	session := s.open(t, s.a)
	fh := s.create(t, s.a, session, "file")
	if resp, err := s.call(t, s.a, session, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Data: []byte("data")}); err != nil || resp.GetErrno() != 0 {
		t.Fatalf("WRITE = %v, %v", resp, err)
	}
	if data, err := os.ReadFile(filepath.Join(s.folder, "file")); err != nil || string(data) != "data" {
		t.Errorf("the share's folder holds %q, %v; want the file written", data, err)
	}

	b, ctx := s.client(t, s.b)
	_, err := b.Open(ctx, &pb.ShareServiceOpenRequest{ShareId: mediaID})
	wantCode(t, "Open by a node with no container on the share", err, connect.CodePermissionDenied)
	_, err = b.Call(ctx, &pb.ShareServiceCallRequest{ShareId: mediaID, Session: session, Call: &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."}, Number: s.numbered.Add(1)})
	wantCode(t, "Call by another node in a's session", err, connect.CodeNotFound)
	a, ctx := s.client(t, s.a)
	_, err = a.Open(ctx, &pb.ShareServiceOpenRequest{ShareId: uuid.NewString()})
	wantCode(t, "Open of a share this node doesn't keep", err, connect.CodeNotFound)
	_, err = a.Open(ctx, &pb.ShareServiceOpenRequest{ShareId: "media"})
	wantCode(t, "Open of a share ID that is no UUID", err, connect.CodeInvalidArgument)
}

// A node's new session of a share ends its old one: its files are closed,
// and its calls refused.
func TestShareServerEndsAReplacedSession(t *testing.T) {
	s := newShareTest(t)
	first := s.open(t, s.a)
	fh := s.create(t, s.a, first, "file")
	second := s.open(t, s.a)
	_, err := s.call(t, s.a, first, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."})
	wantCode(t, "Call in the session replaced", err, connect.CodeNotFound)
	resp, err := s.call(t, s.a, second, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_READ, Handle: fh, Size: 4})
	if err != nil || syscall.Errno(resp.GetErrno()) != syscall.EIO {
		t.Errorf("READ in the new session of a file opened in the old = %v, %v; want EIO", resp, err)
	}
}

// A view that takes a share away from a node ends the node's session: as
// the node loses its last container on it, as the share leaves this node,
// or as its folder changes.
func TestShareServerEndsSessionsTheViewTakesAway(t *testing.T) {
	for change, view := range map[string]func(s *shareTest) ShareView{
		"the caller is gone": func(s *shareTest) ShareView {
			return ShareView{mediaID: {Folder: s.folder, Callers: []uuid.UUID{s.b.id}}}
		},
		"the share is gone": func(*shareTest) ShareView { return nil },
		"the folder changed": func(s *shareTest) ShareView {
			return ShareView{mediaID: {Folder: filepath.Dir(s.folder), Callers: []uuid.UUID{s.a.id}}}
		},
		"the share turned read only": func(s *shareTest) ShareView {
			return ShareView{mediaID: {Folder: s.folder, Callers: []uuid.UUID{s.a.id}, ReadOnly: true}}
		},
	} {
		t.Run(change, func(t *testing.T) {
			s := newShareTest(t)
			session := s.open(t, s.a)
			s.create(t, s.a, session, "file")
			s.server.SetView(view(s))
			_, err := s.call(t, s.a, session, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."})
			wantCode(t, "Call once "+change, err, connect.CodeNotFound)
		})
	}
}

// A read-only share's node refuses each call that would change its folder,
// as EROFS, whatever the caller asks, and the folder stays as it was. The
// calls that read work, and so do opening a file to read, and closing it.
func TestShareServerRefusesEveryChangeToAReadOnlyShare(t *testing.T) {
	s := newShareTest(t)
	if err := os.WriteFile(filepath.Join(s.folder, "file"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("file", filepath.Join(s.folder, "link")); err != nil {
		t.Fatal(err)
	}
	s.server.SetView(ShareView{mediaID: {Folder: s.folder, Callers: []uuid.UUID{s.a.id}, ReadOnly: true}})
	session := s.open(t, s.a)
	run := func(req *pb.FileCallRequest) *pb.FileCallResponse {
		t.Helper()
		resp, err := s.call(t, s.a, session, req)
		if err != nil {
			t.Fatalf("%v in a read-only share = %v", req.GetOp(), err)
		}
		return resp
	}
	opened := run(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: "file", Flags: &pb.FileOpenFlags{}})
	if opened.GetErrno() != 0 {
		t.Fatalf("OPEN to read in a read-only share = %v", opened)
	}
	fh := opened.GetHandle()
	var empty uint64
	for what, req := range map[string]*pb.FileCallRequest{
		"OPEN to write":     {Op: pb.FileOp_FILE_OP_OPEN, Path: "file", Flags: writable},
		"OPEN to truncate":  {Op: pb.FileOp_FILE_OP_OPEN, Path: "file", Flags: &pb.FileOpenFlags{Truncate: true}},
		"CREATE":            {Op: pb.FileOp_FILE_OP_CREATE, Path: "new", Flags: writable, Mode: 0o644},
		"WRITE":             {Op: pb.FileOp_FILE_OP_WRITE, Handle: fh, Data: []byte("more")},
		"SETATTR by path":   {Op: pb.FileOp_FILE_OP_SETATTR, Path: "file", Setattr: &pb.FileSetattr{Size: &empty}},
		"SETATTR by handle": {Op: pb.FileOp_FILE_OP_SETATTR, Handle: fh, Setattr: &pb.FileSetattr{Size: &empty}},
		"MKDIR":             {Op: pb.FileOp_FILE_OP_MKDIR, Path: "dir", Mode: 0o755},
		"REMOVE":            {Op: pb.FileOp_FILE_OP_REMOVE, Path: "file"},
		"RENAME":            {Op: pb.FileOp_FILE_OP_RENAME, Path: "file", NewPath: "moved"},
		"LINK":              {Op: pb.FileOp_FILE_OP_LINK, Path: "file", NewPath: "hard"},
		"SYMLINK":           {Op: pb.FileOp_FILE_OP_SYMLINK, Target: "file", Path: "soft"},
	} {
		if resp := run(req); syscall.Errno(resp.GetErrno()) != syscall.EROFS {
			t.Errorf("%s in a read-only share = %v; want EROFS", what, resp)
		}
	}
	entries, err := os.ReadDir(s.folder)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"file", "link"}) {
		t.Errorf("after the refusals, the folder holds %v; want file and link alone", names)
	}
	wantInFolder(t, s.folder, "file", "data")

	for what, req := range map[string]*pb.FileCallRequest{
		"LSTAT":    {Op: pb.FileOp_FILE_OP_LSTAT, Path: "file"},
		"FSTAT":    {Op: pb.FileOp_FILE_OP_FSTAT, Handle: fh},
		"READDIR":  {Op: pb.FileOp_FILE_OP_READDIR, Path: "."},
		"READLINK": {Op: pb.FileOp_FILE_OP_READLINK, Path: "link"},
		"STATFS":   {Op: pb.FileOp_FILE_OP_STATFS},
		"FSYNC":    {Op: pb.FileOp_FILE_OP_FSYNC, Handle: fh},
	} {
		if resp := run(req); resp.GetErrno() != 0 {
			t.Errorf("%s in a read-only share = %v; want it run", what, resp)
		}
	}
	if resp := run(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_READ, Handle: fh, Size: 16}); resp.GetErrno() != 0 || string(resp.GetData()) != "data" {
		t.Errorf("READ in a read-only share = %v; want \"data\"", resp)
	}
	if resp := run(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: fh}); resp.GetErrno() != 0 {
		t.Errorf("RELEASE in a read-only share = %v; want the file closed", resp)
	}
}

// A share whose folder doesn't open is refused as such: the page says
// there is no such folder.
func TestShareServerRefusesAFolderThatDoesNotOpen(t *testing.T) {
	s := newShareTest(t)
	s.server.SetView(ShareView{mediaID: {Folder: filepath.Join(s.folder, "gone"), Callers: []uuid.UUID{s.a.id}}})
	client, ctx := s.client(t, s.a)
	_, err := client.Open(ctx, &pb.ShareServiceOpenRequest{ShareId: mediaID})
	if !errors.Is(refusedFolder(err), errNoFolder) {
		t.Errorf("Open of a share whose folder is gone = %v, want its refusal, no folder", err)
	}
}

// A session doesn't open on a folder that leads, through a symbolic link
// made after the share was saved, to the node's own files.
func TestShareServerRefusesAFolderThatLeadsToItsOwnFiles(t *testing.T) {
	s := newShareTest(t)
	if err := os.Remove(s.folder); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(s.hub.dir, s.folder); err != nil {
		t.Fatal(err)
	}
	client, ctx := s.client(t, s.a)
	_, err := client.Open(ctx, &pb.ShareServiceOpenRequest{ShareId: mediaID})
	if !errors.Is(refusedFolder(err), errHomestead) {
		t.Errorf("Open of a share whose folder leads to the node's data directory = %v, want its refusal, Homestead's own", err)
	}
}

// A share's folder holding a link to the node's data directory, by the
// data directory's own name, as a container using it may make, is no
// folder of Homestead's: it passes its check, and a session opens on it.
func TestShareServerOpensAFolderHoldingALinkToItsOwnFiles(t *testing.T) {
	s := newShareTest(t)
	if err := os.Symlink(s.hub.dir, filepath.Join(s.folder, filepath.Base(s.hub.dir))); err != nil {
		t.Fatal(err)
	}
	client, ctx := s.client(t, s.b)
	if _, err := client.Check(ctx, &pb.ShareServiceCheckRequest{Path: s.folder}); err != nil {
		t.Errorf("Check of a folder holding a link to the data directory = %v, want it passed", err)
	}
	session := s.open(t, s.a)
	if _, err := s.call(t, s.a, session, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."}); err != nil {
		t.Errorf("LSTAT in the session = %v", err)
	}
}

// A call that changes the folder, sent again with its number, gets the
// answer the first gave, and isn't run again; one that only reads runs
// again. A copy of a call the node has the answer of, as a later call
// shows, is refused, as is one with no number.
func TestShareServerRunsACallOnce(t *testing.T) {
	s := newShareTest(t)
	session := s.open(t, s.a)
	create := &pb.ShareServiceCallRequest{ShareId: mediaID, Session: session, Number: 5, Call: &pb.FileCallRequest{
		Op: pb.FileOp_FILE_OP_CREATE, Path: "file", Flags: &pb.FileOpenFlags{Write: true, Exclusive: true}, Mode: 0o644,
	}}
	first, err := s.callNumbered(t, s.a, create)
	if err != nil || first.GetErrno() != 0 {
		t.Fatalf("CREATE = %v, %v", first, err)
	}
	again, err := s.callNumbered(t, s.a, create)
	if err != nil || again.GetErrno() != 0 || again.GetHandle() != first.GetHandle() {
		t.Errorf("CREATE sent again = %v, %v; want the first answer, %v", again, err, first)
	}
	read := &pb.ShareServiceCallRequest{ShareId: mediaID, Session: session, Number: 6, Call: &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "file"}}
	if resp, err := s.callNumbered(t, s.a, read); err != nil || resp.GetAttr().GetSize() != 0 {
		t.Fatalf("LSTAT = %v, %v; want an empty file", resp, err)
	}
	if err := os.WriteFile(filepath.Join(s.folder, "file"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if resp, err := s.callNumbered(t, s.a, read); err != nil || resp.GetAttr().GetSize() != 4 {
		t.Errorf("LSTAT sent again = %v, %v; want it run again, finding 4 bytes", resp, err)
	}
	_, err = s.callNumbered(t, s.a, &pb.ShareServiceCallRequest{ShareId: mediaID, Session: session, Number: 7, Call: read.GetCall()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.callNumbered(t, s.a, create)
	wantCode(t, "a call answered, as call 7 shows", err, connect.CodeFailedPrecondition)
	_, err = s.callNumbered(t, s.a, &pb.ShareServiceCallRequest{ShareId: mediaID, Session: session, Call: read.GetCall()})
	wantCode(t, "a call with no number", err, connect.CodeInvalidArgument)
}

// Close ends the caller's session, and its files with it; a session ended
// already closes as well.
func TestShareServerClosesASession(t *testing.T) {
	s := newShareTest(t)
	session := s.open(t, s.a)
	s.create(t, s.a, session, "file")
	client, ctx := s.client(t, s.a)
	for range 2 {
		if _, err := client.Close(ctx, &pb.ShareServiceCloseRequest{ShareId: mediaID, Session: session}); err != nil {
			t.Fatalf("Close = %v", err)
		}
	}
	_, err := s.call(t, s.a, session, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."})
	wantCode(t, "Call in the session closed", err, connect.CodeNotFound)
	s.server.mu.Lock()
	defer s.server.mu.Unlock()
	if s.server.sessions[mediaID][s.a.id] != nil {
		t.Error("the session closed is still held")
	}
}

// A session that goes unused, with no call running, is given up; one in
// use, or with a call running, is kept.
func TestShareServerGivesUpAnUnusedSession(t *testing.T) {
	s := newShareTest(t)
	const after = 300 * time.Millisecond
	s.server.abandonedAfter = after
	id := s.open(t, s.a)
	for range 6 {
		time.Sleep(after / 3)
		if _, err := s.call(t, s.a, id, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."}); err != nil {
			t.Fatalf("a call in a session in use = %v", err)
		}
	}
	held := func() *session {
		s.server.mu.Lock()
		defer s.server.mu.Unlock()
		return s.server.sessions[mediaID][s.a.id]
	}
	sess := held()
	sess.begin()
	time.Sleep(2 * after)
	if held() != sess {
		t.Fatal("a session with a call running was given up")
	}
	sess.finish(after)
	eventually(t, "the session unused is given up", func() bool { return held() == nil })
	_, err := s.call(t, s.a, id, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."})
	wantCode(t, "Call in the session given up", err, connect.CodeNotFound)
}

// Check finds a folder the homestead account can list, and leaves nothing
// there. It refuses any other, saying which
// way it can't be a share's: one that leads, through its symbolic links, to
// a directory where the node keeps its own files, or to /dev, among them.
func TestCheck(t *testing.T) {
	s := newShareTest(t)
	client, ctx := s.client(t, s.b)
	check := func(path string) error {
		_, err := client.Check(ctx, &pb.ShareServiceCheckRequest{Path: path})
		return err
	}
	if err := check(s.folder); err != nil {
		t.Fatalf("Check of a folder = %v", err)
	}
	if entries, err := os.ReadDir(s.folder); err != nil || len(entries) != 0 {
		t.Errorf("after Check, the folder holds %v, %v; want nothing", entries, err)
	}
	file := filepath.Join(s.folder, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(s.hub.dir, "inside")
	if err := os.Mkdir(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(s.folder, "link")
	if err := os.Symlink(inside, link); err != nil {
		t.Fatal(err)
	}
	type checkCase struct {
		what, path string
		want       error
	}
	cases := []checkCase{
		{"no folder", filepath.Join(s.folder, "gone"), errNoFolder},
		{"a file", file, errNotAFolder},
		{"the data directory", s.hub.dir, errHomestead},
		{"a folder that holds it", filepath.Dir(s.hub.dir), errHomestead},
		{"a folder inside it", inside, errHomestead},
		{"a link to a folder inside it", link, errHomestead},
		{"/dev", "/dev", errDevices},
	}
	fifo := filepath.Join(s.folder, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	cases = append(cases, checkCase{"a FIFO, which isn't opened", fifo, errNotAFolder})
	// On a file system that ignores case, the data directory in capitals is
	// the data directory.
	if upper := strings.ToUpper(s.hub.dir); upper != s.hub.dir {
		if _, err := os.Stat(upper); err == nil {
			cases = append(cases, checkCase{"the data directory in capitals", upper, errHomestead})
		}
	}
	for _, tc := range cases {
		if err := check(tc.path); !errors.Is(refusedFolder(err), tc.want) {
			t.Errorf("Check of %s = %v, want its refusal, %v", tc.what, err, tc.want)
		}
	}
	wantCode(t, "Check of a relative path", check("media"), connect.CodeInvalidArgument)
	wantCode(t, "Check of a path that isn't clean", check(s.folder+"/"), connect.CodeInvalidArgument)
}

// A share's folder needs the homestead account to list it, as a share is
// saved, not to write in it: Check, CheckFolder and CheckRemoteFolder take
// a folder the account can only read, and refuse any other folder as for
// any share. A writable share of it waits for `sudo homestead fix`:
// FolderAccess says so, and Open refuses it, until the account can write
// there. A read-only share of it opens.
func TestCheckTakesAFolderTheAccountCantWriteIn(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads and writes any folder: the test needs an account a folder shuts out")
	}
	s := newShareTest(t)
	locked, unlisted, unsearched := filepath.Join(s.folder, "locked"), filepath.Join(s.folder, "unlisted"), filepath.Join(s.folder, "unsearched")
	for dir, mode := range map[string]os.FileMode{locked: 0o500, unlisted: 0o300, unsearched: 0o600} {
		if err := os.Mkdir(dir, mode); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(dir, 0o700) })
	}
	client, ctx := s.client(t, s.b)
	check := func(path string) error {
		_, err := client.Check(ctx, &pb.ShareServiceCheckRequest{Path: path})
		return err
	}
	if err := check(locked); err != nil {
		t.Errorf("Check of a folder the account can't write in = %v; want it passed", err)
	}
	for path, want := range map[string]error{
		unlisted:                        errCantRead,
		unsearched:                      errCantRead,
		filepath.Join(s.folder, "gone"): errNoFolder,
		s.hub.dir:                       errHomestead,
		"/dev":                          errDevices,
	} {
		if err := check(path); !errors.Is(refusedFolder(err), want) {
			t.Errorf("Check of %s = %v; want its refusal, %v", path, err, want)
		}
	}
	own := nodefiles.OwnDirs(s.hub.dir)
	if err := CheckFolder("hub1", locked, own); err != nil {
		t.Errorf("CheckFolder of a folder the account can't write in = %v", err)
	}
	if err := CheckRemoteFolder(t.Context(), s.b.h3Client(), s.hub.id, "hub1", s.port.addr, locked); err != nil {
		t.Errorf("CheckRemoteFolder of a folder the account can't write in = %v", err)
	}

	const needsFix = "needs sudo homestead fix on hub1"
	if err := FolderAccess("hub1", locked, own, false); err == nil || err.Error() != needsFix || ProblemOf(err) != pb.ShareFolderProblem_SHARE_FOLDER_PROBLEM_CANT_WRITE {
		t.Errorf("FolderAccess of a writable share's folder the account can't write in = %v (%v); want %q, CANT_WRITE", err, ProblemOf(err), needsFix)
	}
	if err := FolderAccess("hub1", locked, own, true); err != nil {
		t.Errorf("FolderAccess of a read-only share's folder the account can read = %v", err)
	}
	if err := FolderAccess("hub1", unlisted, own, true); err == nil || err.Error() != "Homestead can't read there" {
		t.Errorf("FolderAccess of a folder the account can't list = %v; want \"Homestead can't read there\"", err)
	}
	s.server.SetView(ShareView{mediaID: {Folder: locked, Callers: []uuid.UUID{s.a.id}}})
	a, actx := s.client(t, s.a)
	if _, err := a.Open(actx, &pb.ShareServiceOpenRequest{ShareId: mediaID}); !errors.Is(refusedFolder(err), errCantWrite) {
		t.Errorf("Open of a writable share whose folder the account can't write in = %v; want its refusal, %v", err, errCantWrite)
	}
	s.server.SetView(ShareView{mediaID: {Folder: locked, ReadOnly: true, Callers: []uuid.UUID{s.a.id}}})
	if _, err := a.Open(actx, &pb.ShareServiceOpenRequest{ShareId: mediaID}); err != nil {
		t.Errorf("Open of a read-only share whose folder the account can read = %v", err)
	}
	if err := os.Chmod(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := FolderAccess("hub1", locked, own, false); err != nil {
		t.Errorf("FolderAccess once the account can write in the folder = %v", err)
	}
}

// A folder that can't be a share's is told in a few words, which name its
// node where they say where: checked on this node, or on another.
func TestFolderCheckWords(t *testing.T) {
	s := newShareTest(t)
	h := s.b.h3Client()
	for _, tc := range []struct{ path, want string }{
		{filepath.Join(s.folder, "gone"), "no such folder on hub1"},
		{s.hub.dir, "Homestead's own folder"},
		{"/dev", "a device folder"},
	} {
		if err := CheckFolder("hub1", tc.path, nodefiles.OwnDirs(s.hub.dir)); err == nil || err.Error() != tc.want {
			t.Errorf("CheckFolder(%s) = %v, want %q", tc.path, err, tc.want)
		}
		if err := CheckRemoteFolder(t.Context(), h, s.hub.id, "hub1", s.port.addr, tc.path); err == nil || err.Error() != tc.want {
			t.Errorf("CheckRemoteFolder(%s) = %v, want %q", tc.path, err, tc.want)
		}
	}
	if err := CheckRemoteFolder(t.Context(), h, s.hub.id, "hub1", s.port.addr, s.folder); err != nil {
		t.Errorf("CheckRemoteFolder of a folder that can be a share's = %v", err)
	}
	if err := CheckRemoteFolder(t.Context(), s.a.h3Client(), s.hub.id, "hub1", s.port.addr, s.folder); err == nil || err.Error() != "hub1 refused the check" {
		t.Errorf("CheckRemoteFolder by a node that may not lead = %v, want \"hub1 refused the check\"", err)
	}
	s.cluster.setMember(s.a.id, ca.NotMember())
	if err := CheckRemoteFolder(t.Context(), s.a.h3Client(), s.hub.id, "hub1", s.port.addr, s.folder); err == nil || err.Error() != "waiting for hub1" {
		t.Errorf("CheckRemoteFolder by a node hub1 has no record of = %v, want \"waiting for hub1\"", err)
	}
	s.cluster.setMember(s.b.id, ca.Removed())
	if err := CheckRemoteFolder(t.Context(), h, s.hub.id, "hub1", s.port.addr, s.folder); err == nil || err.Error() != "hub1 refused this node" {
		t.Errorf("CheckRemoteFolder by a node removed = %v, want \"hub1 refused this node\"", err)
	}
	s.port.stop()
	if err := CheckRemoteFolder(t.Context(), h, s.hub.id, "hub1", s.port.addr, s.folder); err == nil || err.Error() != "hub1 is offline" {
		t.Errorf("CheckRemoteFolder with the node away = %v, want \"hub1 is offline\"", err)
	}
}

// A check that the node takes too long over, as one of a disk spun down,
// says the node didn't answer: it is there, not offline.
func TestFolderCheckOfASlowNode(t *testing.T) {
	s := newShareTest(t)
	s.port.stop()
	s.port = s.cluster.serveWith(t, s.port.addr, s.hub, s.server, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == pbconnect.ShareServiceCheckProcedure {
				<-req.Context().Done()
			}
			next.ServeHTTP(w, req)
		})
	})
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if err := CheckRemoteFolder(ctx, s.b.h3Client(), s.hub.id, "hub1", s.port.addr, s.folder); err == nil || err.Error() != "hub1 didn't answer" {
		t.Errorf("CheckRemoteFolder of a node that takes too long = %v, want \"hub1 didn't answer\"", err)
	}
}
