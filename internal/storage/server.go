package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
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
// folder on this node, over the folder backend, or, in the services, a
// Cluster folder's copy in charge (CopyInCharge), to the nodes its view
// allows. It must be served behind transport.RequireNode, which names the
// calling node, or under the services' own check of the caller their daemon
// names (transport.WithCallingNode). Who may call is this node's view of
// the cluster's records alone (SetView): no node holds a share, and nothing
// is locked.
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
	// bootID tells the machine's boot: machineBootID, but in tests.
	bootID func() (string, error)
	calls  sync.WaitGroup // the calls running; each starts under mu, before stopping is set
	// finished is closed once the server is stopping, and has finished its
	// calls, or waits for them no longer (Stop).
	finished chan struct{}

	mu       sync.Mutex
	view     ShareView
	sessions map[string]map[uuid.UUID]*session // by share ID, then by calling node
	stopping bool                              // Stop has begun: no session opens, and no call begins
}

var _ pbconnect.ShareServiceHandler = (*ShareServer)(nil)

// ShareView is the shares this node keeps, by ID.
type ShareView map[string]ServedShare

// ServedShare is a share this node keeps: its folder, whether it is read
// only, or the copy in charge of the Cluster folder it is, and the nodes
// that may call it, those assigned a container whose file names it.
type ServedShare struct {
	Folder   string // absolute, on this node; empty for a Cluster folder's
	ReadOnly bool   // every call that would change the folder is refused
	// Cluster is the copy in charge of the Cluster folder the share is, which
	// each session sees through a view of its own (CopyInCharge.session):
	// nil for a folder's share.
	Cluster *CopyInCharge
	Callers []uuid.UUID
}

// sameServing reports whether a and b serve the same files the same way:
// the same folder, read only or not, or the same copy in charge, open
// once. Their callers don't count.
func sameServing(a, b ServedShare) bool {
	return a.Folder == b.Folder && a.ReadOnly == b.ReadOnly && a.Cluster == b.Cluster
}

// serving says what a session of sh serves, on a machine whose boot is
// boot, for its node to compare (ShareServiceOpenResponse.serving): it goes
// on in another session that serves the same.
func (sh ServedShare) serving(boot string) string {
	what := fmt.Sprintf("folder %q", sh.Folder)
	if sh.Cluster != nil {
		what = fmt.Sprintf("generation %d", sh.Cluster.f.generation)
	}
	return fmt.Sprintf("%s, read only %t, boot %s", what, sh.ReadOnly, boot)
}

// NewShareServer returns the ShareService of this node, whose own files are
// in ownDirs (nodefiles.OwnDirs), which checks a folder for the nodes
// mayCheck allows, and serves no share until SetView.
func NewShareServer(ownDirs []string, mayCheck func(node uuid.UUID) bool, log *slog.Logger) *ShareServer {
	return &ShareServer{
		handles: newHandleSource(), ownDirs: ownDirs, mayCheck: mayCheck, log: log, abandonedAfter: sessionAbandonedAfter, bootID: machineBootID,
		finished: make(chan struct{}), sessions: map[string]map[uuid.UUID]*session{},
	}
}

// noticeLimit is how long a server that stops waits, once it has finished
// its calls, for each node to ask which of them ran. A node may have to
// connect again first, as when the daemon that passes its calls on has just
// restarted too: the limit gives it the 10 seconds after which it finds its
// connection dead (transport.QUICConfig), and then five tries, of a
// 5-second handshake and a retryPause each. A node that isn't there holds the
// stop up for all of it, while the others' calls wait. It bounds that step
// of the shutdown, not a file call stuck in the file system.
const noticeLimit = 45 * time.Second

// errStopping is why a server that stops refuses a call.
var errStopping = errors.New("storage: the share's server is stopping")

// Stop stops the server cleanly, once, for good: it takes no more calls,
// waits for those running until ctx ends, and then tells each node that has
// a session which of its calls ran (AwaitStop). It returns once each has
// asked, or after noticeLimit. The caller serves the port meanwhile, and
// lets the answers under way end before it closes it.
func (s *ShareServer) Stop(ctx context.Context) {
	s.mu.Lock()
	s.stopping = true
	s.mu.Unlock()
	ran := make(chan struct{})
	go func() {
		s.calls.Wait()
		close(ran)
	}()
	select {
	case <-ran:
	case <-ctx.Done():
		s.log.Warn("storage: calls of shares still run as their server stops: their nodes are told so")
	}
	close(s.finished)
	s.mu.Lock()
	var sessions []*session
	for _, byNode := range s.sessions {
		sessions = slices.AppendSeq(sessions, maps.Values(byNode))
	}
	s.mu.Unlock()
	limit, cancel := context.WithTimeout(context.Background(), noticeLimit)
	defer cancel()
	unasked := 0
	for _, sess := range sessions {
		select {
		case <-sess.hasNotice:
		case <-sess.ended:
		case <-limit.Done():
			if !sess.settled() {
				unasked++
			}
		}
	}
	if unasked > 0 {
		s.log.Warn("storage: nodes didn't ask which of their calls ran, as their shares' server stopped: a call of theirs may fail", "sessions", len(sessions), "unasked", unasked, "limit", noticeLimit)
	}
}

// SetView sets the shares this node keeps, which the server takes over: the
// caller doesn't change it afterwards. It ends each session the view no
// longer allows: of a share this node no longer keeps, or whose folder, or
// copy in charge, changed, or that turned read only or writable, or of a
// node no longer among its callers.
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

// allows reports whether the view lets node use share id in sess, served
// as it was opened. s.mu is held.
func (s *ShareServer) allows(id string, node uuid.UUID, sess *session) bool {
	sh, ok := s.view[id]
	return ok && sameServing(sh, sess.share) && slices.Contains(sh.Callers, node)
}

// end closes the files of each of sessions, and every file open in them,
// logging what doesn't close.
func (s *ShareServer) end(sessions []*session) {
	for _, sess := range sessions {
		if err := sess.end(); err != nil {
			s.log.Warn("storage: an ended share session's files didn't all close", "folder", sess.share.where(), "err", err)
		}
	}
}

// Open starts the caller's session of a share, as storage.proto states.
// A folder is checked and opened outside the lock (openShareFolder), and
// the view asked again once it is: a view set meanwhile may have taken the
// share away. A Cluster folder's session is a view of its copy in charge of
// its own.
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
	boot, err := s.bootID()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	files, err := s.open(id, sh)
	if err != nil {
		return nil, err
	}
	sess := newSession(files, sh, s.abandonedAfter, func(sess *session) { s.giveUp(id, node, sess) })
	s.mu.Lock()
	var refused error
	switch {
	case s.stopping:
		refused = connect.NewError(connect.CodeUnavailable, errStopping.Error())
	case !s.allows(id, node, sess):
		refused = connect.Errorf(connect.CodeNotFound, "storage: share %s changed as its session opened", id)
	}
	if refused != nil {
		s.mu.Unlock()
		s.end([]*session{sess})
		return nil, refused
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
	return &pb.ShareServiceOpenResponse{Session: sess.id, Serving: sh.serving(boot)}, nil
}

// where names the folder sh serves, for a log: a folder by its path on
// this node, a Cluster folder by its path in its container.
func (sh ServedShare) where() string {
	if sh.Cluster != nil {
		return sh.Cluster.f.path + " in " + sh.Cluster.f.container
	}
	return sh.Folder
}

// open opens the files of a session of share id, served as sh says.
func (s *ShareServer) open(id string, sh ServedShare) (fileServer, error) {
	if sh.Cluster != nil {
		return sh.Cluster.session(), nil
	}
	f, err := openShareFolder(sh.Folder, s.ownDirs, s.handles, sh.ReadOnly, s.log)
	if err != nil {
		return nil, folderRefusal(fmt.Errorf("storage: the folder of share %s: %w", id, err))
	}
	return f, nil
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

// session returns node's session id of share, or NotFound. s.mu is held.
func (s *ShareServer) session(share, id string, node uuid.UUID) (*session, error) {
	sess := s.sessions[share][node]
	if sess == nil || sess.id != id {
		return nil, connect.Errorf(connect.CodeNotFound, "storage: node %s has no session %q of share %s", node, id, share)
	}
	return sess, nil
}

// Call runs one file operation in the caller's session of a share, once
// (session.run), unless the server is stopping: the call is then refused as
// one that didn't run (CallNotSent), whether its session has ended or not.
// The operation runs outside the lock: a session ended
// meanwhile closes its files, and the operation fails with EIO.
func (s *ShareServer) Call(ctx context.Context, req *pb.ShareServiceCallRequest) (*pb.ShareServiceCallResponse, error) {
	node, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return nil, CallNotSent(errStopping)
	}
	sess, err := s.session(req.GetShareId(), req.GetSession(), node)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.calls.Add(1)
	defer s.calls.Done()
	sess.begin()
	defer sess.finish(s.abandonedAfter)
	s.mu.Unlock()
	result, err := sess.run(ctx, req.GetNumber(), req.GetAwaiting(), req.GetCall())
	if err != nil {
		return nil, err
	}
	return &pb.ShareServiceCallResponse{Result: result}, nil
}

// AwaitStop answers once the server stops (Stop), with what became of the
// calls of the caller's session (session.notice), as storage.proto states.
// It isn't a call running in the session, which may go unused meanwhile.
func (s *ShareServer) AwaitStop(ctx context.Context, req *pb.ShareServiceAwaitStopRequest) (*pb.ShareServiceAwaitStopResponse, error) {
	node, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	sess, err := s.session(req.GetShareId(), req.GetSession(), node)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case <-s.finished:
		notice := sess.notice()
		sess.told()
		return notice, nil
	case <-sess.ended:
		return nil, connect.Errorf(connect.CodeNotFound, "storage: session %q of share %s has ended", req.GetSession(), req.GetShareId())
	case <-ctx.Done():
		return nil, connect.NewError(connect.CodeUnavailable, "storage: the call ended before the server stopped").WithCause(ctx.Err())
	}
}

// Check checks a folder for a share, read only or not, as storage.proto
// states (checkFolder), for a node that may lead.
func (s *ShareServer) Check(ctx context.Context, req *pb.ShareServiceCheckRequest) (*pb.ShareServiceCheckResponse, error) {
	if err := s.mayAsk(ctx, req.GetPath()); err != nil {
		return nil, err
	}
	if err := checkFolder(req.GetPath(), s.ownDirs); err != nil {
		return nil, folderRefusal(err)
	}
	return &pb.ShareServiceCheckResponse{}, nil
}

// Browse lists a folder's folders, to choose a share's folder by, as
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
// transport.RequireNode, nor under the services' transport.WithCallingNode.
func caller(ctx context.Context) (uuid.UUID, error) {
	id, ok := transport.NodeFromContext(ctx)
	if !ok {
		return uuid.Nil, connect.NewError(connect.CodeInternal, "storage: the call names no calling node: its service must be served behind transport.RequireNode, or the services' check of the caller")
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
