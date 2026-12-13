package storage

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"time"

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
	ownDirs []string // where this node keeps its own files, which no share reaches
	// mayCheck reports whether a node may have this node check a folder:
	// one that may lead, as a share is saved on the leader.
	mayCheck func(node uuid.UUID) bool
	log      *slog.Logger
	// abandonedAfter is how long a session goes unused before it is given
	// up: sessionAbandonedAfter, but in tests.
	abandonedAfter time.Duration

	mu       sync.Mutex
	view     ShareView
	sessions map[string]map[uuid.UUID]*session // by share ID, then by calling node
}

var _ pbconnect.ShareServiceHandler = (*ShareServer)(nil)

// ShareView is the shares this node keeps, by ID.
type ShareView map[string]ServedShare

// ServedShare is a share this node keeps: its folder, whether it is read
// only, and the nodes that may call it, those assigned a container whose
// file names it.
type ServedShare struct {
	Folder   string // absolute, on this node
	ReadOnly bool   // every call that would change the folder is refused
	Callers  []uuid.UUID
}

// NewShareServer returns the ShareService of this node, whose own files are
// in ownDirs (nodefiles.OwnDirs), which checks a folder for the nodes
// mayCheck allows, and serves no share until SetView.
func NewShareServer(ownDirs []string, mayCheck func(node uuid.UUID) bool, log *slog.Logger) *ShareServer {
	return &ShareServer{
		handles: newHandleSource(), ownDirs: ownDirs, mayCheck: mayCheck, log: log, abandonedAfter: sessionAbandonedAfter,
		sessions: map[string]map[uuid.UUID]*session{},
	}
}

// SetView sets the shares this node keeps, which the server takes over: the
// caller doesn't change it afterwards. It ends each session the view no
// longer allows: of a share this node no longer keeps, or whose folder
// changed, or that turned read only or writable, or of a node no longer
// among its callers.
func (s *ShareServer) SetView(v ShareView) {
	s.mu.Lock()
	s.view = v
	var ended []*session
	for id, byNode := range s.sessions {
		for node, sess := range byNode {
			if !s.allows(id, node, sess) {
				ended = append(ended, sess)
				s.forget(id, node)
			}
		}
	}
	s.mu.Unlock()
	s.end(ended)
}

// allows reports whether the view lets node use share id in sess, its
// folder as it was opened. s.mu is held.
func (s *ShareServer) allows(id string, node uuid.UUID, sess *session) bool {
	sh, ok := s.view[id]
	return ok && sh.Folder == sess.path && sh.ReadOnly == sess.folder.readOnly && slices.Contains(sh.Callers, node)
}

// end closes the folder of each of sessions, and every file open in it,
// logging what doesn't close.
func (s *ShareServer) end(sessions []*session) {
	for _, sess := range sessions {
		sess.unused.Stop()
		if err := sess.folder.close(); err != nil {
			s.log.Warn("storage: an ended share session's files didn't all close", "folder", sess.path, "err", err)
		}
	}
}

// Open starts the caller's session of a share, as storage.proto states.
// The folder is checked and opened outside the lock (openShareFolder), and
// the view asked again once it is: a view set meanwhile may have taken the
// share away.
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
	f, err := openShareFolder(sh.Folder, s.ownDirs, s.handles, sh.ReadOnly)
	if err != nil {
		return nil, folderRefusal(fmt.Errorf("storage: the folder of share %s: %w", id, err))
	}
	sess := newSession(f, sh.Folder, s.abandonedAfter, func(sess *session) { s.giveUp(id, node, sess) })
	s.mu.Lock()
	if !s.allows(id, node, sess) {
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

// giveUp ends sess, node's session of share id, which has gone unused, if
// it is still the node's session, and no call has begun in it since.
func (s *ShareServer) giveUp(id string, node uuid.UUID, sess *session) {
	s.mu.Lock()
	if s.sessions[id][node] != sess || !sess.idle() {
		s.mu.Unlock()
		return
	}
	s.forget(id, node)
	s.mu.Unlock()
	s.log.Info("storage: a node's session of a share went unused, and was ended", "share", id, "node", node)
	s.end([]*session{sess})
}

// forget forgets node's session of share id. s.mu is held.
func (s *ShareServer) forget(id string, node uuid.UUID) {
	delete(s.sessions[id], node)
	if len(s.sessions[id]) == 0 {
		delete(s.sessions, id)
	}
}

// Close ends the caller's session of a share, as storage.proto states.
func (s *ShareServer) Close(ctx context.Context, req *pb.ShareServiceCloseRequest) (*pb.ShareServiceCloseResponse, error) {
	node, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	sess := s.sessions[req.GetShareId()][node]
	if sess == nil || sess.id != req.GetSession() {
		s.mu.Unlock()
		return &pb.ShareServiceCloseResponse{}, nil
	}
	s.forget(req.GetShareId(), node)
	s.mu.Unlock()
	s.end([]*session{sess})
	return &pb.ShareServiceCloseResponse{}, nil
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

// Call runs one file operation in the caller's session of a share, once
// (session.run). The operation runs outside the lock: a session ended
// meanwhile closes its files, and the operation fails with EIO.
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
	sess.begin()
	defer sess.finish(s.abandonedAfter)
	result, err := sess.run(ctx, req.GetNumber(), req.GetAwaiting(), req.GetCall())
	if err != nil {
		return nil, err
	}
	return &pb.ShareServiceCallResponse{Result: result}, nil
}

// Check checks a folder for a share, read only or not, as storage.proto
// states (checkFolder), for a node that may lead.
func (s *ShareServer) Check(ctx context.Context, req *pb.ShareServiceCheckRequest) (*pb.ShareServiceCheckResponse, error) {
	if err := s.mayAsk(ctx, req.GetPath()); err != nil {
		return nil, err
	}
	if err := checkFolder(req.GetPath(), s.ownDirs, req.GetReadOnly()); err != nil {
		return nil, folderRefusal(err)
	}
	return &pb.ShareServiceCheckResponse{}, nil
}

// Browse lists a folder's folders for a share's folder picker, as
// storage.proto states (browseFolder), for a node that may lead, until the
// caller gives up.
func (s *ShareServer) Browse(ctx context.Context, req *pb.ShareServiceBrowseRequest) (*pb.ShareServiceBrowseResponse, error) {
	if err := s.mayAsk(ctx, req.GetPath()); err != nil {
		return nil, err
	}
	resp, err := browseFolder(ctx, req.GetPath(), s.ownDirs, s.log)
	switch {
	case err != nil && ctx.Err() != nil:
		return nil, err // the caller gave up: its code is the context's
	case err != nil:
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	return resp, nil
}

// mayAsk returns nil if the caller of ctx may ask about dir, a folder on
// this node, as Check and Browse do: it may lead, and dir is absolute and
// clean.
func (s *ShareServer) mayAsk(ctx context.Context, dir string) error {
	node, err := caller(ctx)
	if err != nil {
		return err
	}
	if !s.mayCheck(node) {
		return connect.Errorf(connect.CodePermissionDenied, "storage: node %s may not ask about a folder: only a node that may lead does", node)
	}
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return connect.Errorf(connect.CodeInvalidArgument, "storage: %q isn't an absolute, clean path", dir)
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
