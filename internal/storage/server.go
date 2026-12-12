package storage

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/transport"
)

// ShareServer is ShareService: it serves the shares this node keeps, each a
// folder on this node, to the nodes its view allows, over the folder
// backend. It must be served behind transport.RequireNode, which names the
// calling node. Who may call is this node's view of the cluster's records
// alone (SetView): no node holds a share, and nothing is locked.
type ShareServer struct {
	handles *handleSource
	log     *slog.Logger

	mu       sync.Mutex
	view     ShareView
	sessions map[string]map[uuid.UUID]*session // by share ID, then by calling node
}

var _ pbconnect.ShareServiceHandler = (*ShareServer)(nil)

// ShareView is the shares this node keeps, by ID.
type ShareView map[string]ServedShare

// ServedShare is a share this node keeps: its folder, and the nodes that
// may call it, those assigned a container whose file names it.
type ServedShare struct {
	Folder  string // absolute, on this node
	Callers []uuid.UUID
}

// session is a node's session of a share: the share's folder, opened for
// it, with the files it opened.
type session struct {
	id     string
	folder *folder
	path   string // the folder's, as it was opened
}

// NewShareServer returns the ShareService of this node, which serves no
// share until SetView.
func NewShareServer(log *slog.Logger) *ShareServer {
	return &ShareServer{handles: newHandleSource(), log: log, sessions: map[string]map[uuid.UUID]*session{}}
}

// SetView sets the shares this node keeps, which the server takes over: the
// caller doesn't change it afterwards. It ends each session the view no
// longer allows: of a share this node no longer keeps, or whose folder
// changed, or of a node no longer among its callers.
func (s *ShareServer) SetView(v ShareView) {
	s.mu.Lock()
	s.view = v
	var ended []*session
	for id, byNode := range s.sessions {
		for node, sess := range byNode {
			if !s.allows(id, node, sess.path) {
				ended = append(ended, sess)
				delete(byNode, node)
			}
		}
		if len(byNode) == 0 {
			delete(s.sessions, id)
		}
	}
	s.mu.Unlock()
	s.end(ended)
}

// allows reports whether the view lets node use share id with its folder at
// path. s.mu is held.
func (s *ShareServer) allows(id string, node uuid.UUID, path string) bool {
	sh, ok := s.view[id]
	return ok && sh.Folder == path && slices.Contains(sh.Callers, node)
}

// end closes the folder of each of sessions, and every file open in it,
// logging what doesn't close.
func (s *ShareServer) end(sessions []*session) {
	for _, sess := range sessions {
		if err := sess.folder.close(); err != nil {
			s.log.Warn("storage: an ended share session's files didn't all close", "folder", sess.path, "err", err)
		}
	}
}

// Open starts the caller's session of a share, as storage.proto states.
// The folder is opened outside the lock, and the view asked again once it
// is: a view set meanwhile may have taken the share away.
func (s *ShareServer) Open(ctx context.Context, req *pb.ShareServiceOpenRequest) (*pb.ShareServiceOpenResponse, error) {
	node, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	id := req.GetShareId()
	if err := checkShareID(id); err != nil {
		return nil, err
	}
	s.mu.Lock()
	sh, err := s.served(id, node)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	f, err := openFolder(sh.Folder, s.handles)
	if err != nil {
		return nil, connect.Errorf(connect.CodeFailedPrecondition, "storage: the folder of share %s: %v", id, err).WithCause(err)
	}
	sess := &session{id: rand.Text(), folder: f, path: sh.Folder}
	s.mu.Lock()
	if !s.allows(id, node, sess.path) {
		s.mu.Unlock()
		s.end([]*session{sess})
		return nil, connect.Errorf(connect.CodeNotFound, "storage: share %s changed as its session opened", id)
	}
	if s.sessions[id] == nil {
		s.sessions[id] = map[uuid.UUID]*session{}
	}
	old := s.sessions[id][node]
	s.sessions[id][node] = sess
	s.mu.Unlock()
	if old != nil {
		s.end([]*session{old})
	}
	return &pb.ShareServiceOpenResponse{Session: sess.id}, nil
}

// served returns share id, if this node keeps it and node may call it.
// s.mu is held.
func (s *ShareServer) served(id string, node uuid.UUID) (ServedShare, error) {
	sh, ok := s.view[id]
	switch {
	case !ok:
		return ServedShare{}, connect.Errorf(connect.CodeNotFound, "storage: this node keeps no share %s", id)
	case !slices.Contains(sh.Callers, node):
		return ServedShare{}, connect.Errorf(connect.CodePermissionDenied, "storage: node %s is assigned no container that uses share %s", node, id)
	}
	return sh, nil
}

// Call runs one file operation in the caller's session of a share. The
// operation runs outside the lock: a session ended meanwhile closes its
// files, and the operation fails with EIO.
func (s *ShareServer) Call(ctx context.Context, req *pb.ShareServiceCallRequest) (*pb.ShareServiceCallResponse, error) {
	node, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	sess := s.sessions[req.GetShareId()][node]
	s.mu.Unlock()
	if sess == nil || sess.id != req.GetSession() {
		return nil, connect.Errorf(connect.CodeNotFound, "storage: node %s has no session %q of share %s", node, req.GetSession(), req.GetShareId())
	}
	return &pb.ShareServiceCallResponse{Result: sess.folder.call(req.GetCall())}, nil
}

// Check checks a folder for a share, as storage.proto states.
func (s *ShareServer) Check(_ context.Context, req *pb.ShareServiceCheckRequest) (*pb.ShareServiceCheckResponse, error) {
	dir := req.GetPath()
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "storage: %q isn't an absolute, clean path", dir)
	}
	switch err := CheckFolder(dir); {
	case errors.Is(err, ErrNoFolder):
		return nil, connect.NewError(connect.CodeNotFound, err.Error()).WithCause(err)
	case errors.Is(err, ErrCantWrite):
		return nil, connect.NewError(connect.CodePermissionDenied, err.Error()).WithCause(err)
	case err != nil:
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	return &pb.ShareServiceCheckResponse{}, nil
}

// The ways a folder can't be a share's (CheckFolder).
var (
	ErrNoFolder  = errors.New("no such folder")
	ErrCantWrite = errors.New("can't make and remove a file there")
)

// CheckFolder returns nil if dir, a path on this node, can be a share's
// folder: it is a folder, and this process can make and remove a file in
// it. Otherwise it returns ErrNoFolder, for no folder there, or
// ErrCantWrite, wrapping why.
func CheckFolder(dir string) error {
	info, err := os.Stat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return fmt.Errorf("storage: %s: %w", dir, ErrNoFolder)
	case err != nil:
		return fmt.Errorf("storage: %w: %w", ErrCantWrite, err)
	case !info.IsDir():
		return fmt.Errorf("storage: %s is a %v: %w", dir, info.Mode().Type(), ErrNoFolder)
	}
	f, err := os.CreateTemp(dir, ".homestead-check-")
	if err != nil {
		return fmt.Errorf("storage: %w: %w", ErrCantWrite, err)
	}
	if err := errors.Join(f.Close(), os.Remove(f.Name())); err != nil {
		return fmt.Errorf("storage: %w: %w", ErrCantWrite, err)
	}
	return nil
}

// caller returns the node that made the call whose context ctx is. A call
// with no calling node is a programming error: the service is not behind
// transport.RequireNode.
func caller(ctx context.Context) (uuid.UUID, error) {
	id, ok := transport.NodeFromContext(ctx)
	if !ok {
		return uuid.Nil, connect.NewError(connect.CodeInternal, "storage: the call names no calling node: ShareService must be served behind transport.RequireNode")
	}
	return id, nil
}

// checkShareID returns InvalidArgument unless id is a UUID's canonical
// text, and not the nil UUID.
func checkShareID(id string) error {
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id || parsed == uuid.Nil {
		return connect.Errorf(connect.CodeInvalidArgument, "storage: share ID %q isn't a canonical UUID other than the nil one", id)
	}
	return nil
}
