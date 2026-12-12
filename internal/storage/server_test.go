package storage

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/transport"
)

// mediaID is the ID of the share the tests serve, Media.
const mediaID = "7d0c35f4-1b1e-4a8e-9a43-6f6f3c1d2b5a"

// shareTest is node hub1 serving share Media, a folder of its own, over
// HTTP/3, to node a: node b may not call it.
type shareTest struct {
	cluster  *testCluster
	hub      *testNode
	a, b     *testNode
	server   *ShareServer
	port     *testPort
	folder   string
	nodeName string
}

func newShareTest(t *testing.T) *shareTest {
	t.Helper()
	c := newTestCluster(t)
	s := &shareTest{cluster: c, hub: c.node(t), a: c.node(t), b: c.node(t), folder: filepath.Join(t.TempDir(), "media"), nodeName: "hub1"}
	if err := os.Mkdir(s.folder, 0o755); err != nil {
		t.Fatal(err)
	}
	s.server = NewShareServer(slog.New(slog.DiscardHandler))
	s.server.SetView(ShareView{mediaID: {Folder: s.folder, Callers: []uuid.UUID{s.a.id}}})
	s.port = c.serve(t, s.hub, s.server)
	return s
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

// call runs req as node n in its session of Media.
func (s *shareTest) call(t *testing.T, n *testNode, session string, req *pb.FileCallRequest) (*pb.FileCallResponse, error) {
	t.Helper()
	client, ctx := s.client(t, n)
	resp, err := client.Call(ctx, &pb.ShareServiceCallRequest{ShareId: mediaID, Session: session, Call: req})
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
	_, err = b.Call(ctx, &pb.ShareServiceCallRequest{ShareId: mediaID, Session: session, Call: &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."}})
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

// A share whose folder doesn't open is refused as such: the page says
// there is no such folder.
func TestShareServerRefusesAFolderThatDoesNotOpen(t *testing.T) {
	s := newShareTest(t)
	s.server.SetView(ShareView{mediaID: {Folder: filepath.Join(s.folder, "gone"), Callers: []uuid.UUID{s.a.id}}})
	client, ctx := s.client(t, s.a)
	_, err := client.Open(ctx, &pb.ShareServiceOpenRequest{ShareId: mediaID})
	wantCode(t, "Open of a share whose folder is gone", err, connect.CodeFailedPrecondition)
}

// Check finds a folder the homestead account can make and remove a file in,
// and leaves nothing there; it tells no folder from one it can't write.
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
	wantCode(t, "Check of no folder", check(filepath.Join(s.folder, "gone")), connect.CodeNotFound)
	wantCode(t, "Check of a file", check(file), connect.CodeNotFound)
	wantCode(t, "Check of a relative path", check("media"), connect.CodeInvalidArgument)
	wantCode(t, "Check of a path that isn't clean", check(s.folder+"/"), connect.CodeInvalidArgument)
	if os.Geteuid() == 0 {
		t.Skip("root writes in any folder")
	}
	locked := filepath.Join(s.folder, "locked")
	if err := os.Mkdir(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "Check of a folder the account can't write", check(locked), connect.CodePermissionDenied)
	if err := CheckFolder(locked); !errors.Is(err, ErrCantWrite) {
		t.Errorf("CheckFolder of a folder the account can't write = %v, want ErrCantWrite", err)
	}
}
