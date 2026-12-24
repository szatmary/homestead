package storage

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/reflect/protoreflect"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/transport"
)

// A share on another node is mounted over a session (ShareServer.Open),
// whose calls go to that node over HTTP/3. No timer cuts a call off: it
// lasts as long as the node takes, while the connection lives, and QUIC
// finds a node gone (transport.QUICConfig). A call whose connection fails
// is sent again, with its number, so the node runs it once: a brief blip
// does no harm.
//
// The sessions are in the server's memory. Once it answers that it has none
// (sessionGone), as it does when it has restarted, the share is resumed in
// a new session: every file open is opened again there, by its path as it
// is now, while the calls wait, and the kernel keeps its handles
// (openedFiles). A file that isn't there any more, or doesn't open, fails
// alone, with EIO, as does one whose file system can't tell it from a new
// file (fileIdentity). A server that serves something else, as after a reboot,
// is no match: the session breaks.
//
// The node is waited for for noAnswerFor while it doesn't answer, and for
// notReadyFor while it answers but isn't ready, as one that has yet to read
// the cluster's records. Then every call fails with EIO, and the session is
// broken: the share is mounted afresh, once its containers have let go of
// it. A keepalive call every shareKeepalive finds each while no container
// calls.
const (
	noAnswerFor    = 2 * time.Minute
	notReadyFor    = 10 * time.Minute
	shareKeepalive = 20 * time.Second
	// shareCloseTimeout bounds the call that ends a session as its share
	// is unmounted, which nothing waits for.
	shareCloseTimeout = 10 * time.Second
)

// credentials are the TLS credentials the storage-client calls other nodes
// with, read from the node's data directory: its node certificate, read
// again whenever node.crt changes, as after a renewal, with the cluster CA
// beside it.
type credentials struct {
	dir string

	mu      sync.Mutex
	modTime time.Time // node.crt's, when read
	cert    *tls.Certificate
	current func(rawCerts [][]byte) error // a node certificate from the cluster CA, unexpired
}

// refresh reads the credentials again if node.crt has changed since they
// were read.
func (c *credentials) refresh() error {
	info, err := os.Stat(nodefiles.NodeCertPath(c.dir))
	if err != nil {
		return fmt.Errorf("storage: the node certificate: %w", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cert != nil && info.ModTime().Equal(c.modTime) {
		return nil
	}
	id, err := nodefiles.LoadIdentity(c.dir)
	if err != nil {
		return err
	}
	certs, err := nodefiles.LoadCerts(c.dir)
	if err != nil {
		return err
	}
	cert, err := nodefiles.KeyPair(certs.Node, id.CertKey, "node.crt")
	if err != nil {
		return err
	}
	current, err := ca.VerifyServer(certs.CA, time.Now)
	if err != nil {
		return fmt.Errorf("storage: the cluster CA certificate: %w", err)
	}
	c.modTime, c.cert, c.current = info.ModTime(), cert, current
	return nil
}

// certificate is the transport.CertSource of the node certificate.
func (c *credentials) certificate() (*tls.Certificate, error) {
	if err := c.refresh(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cert, nil
}

// verifier is the transport.PeerVerifier of the storage-client, which has no
// member list: a node certificate from the cluster CA, unexpired, passes. The
// storage-client serves no node, and only a server excuses expiry: asking it
// to is a programming error.
func (c *credentials) verifier(allowExpired bool) func(rawCerts [][]byte) error {
	if allowExpired {
		panic("storage: the storage-client's verifier was asked to excuse expiry, which only a server does")
	}
	return func(rawCerts [][]byte) error {
		if err := c.refresh(); err != nil {
			return err
		}
		c.mu.Lock()
		check := c.current
		c.mu.Unlock()
		return check(rawCerts)
	}
}

// NewShareClient returns a client of the ShareService at baseURL, called
// with h. Every ShareService client is made here, so that none uses
// compression: on a Pi, the CPU is what's short.
func NewShareClient(h *http.Client, baseURL string) pbconnect.ShareServiceClient {
	return pbconnect.NewShareServiceClient(connect.NewClient(connecthttp.NewTransport(h, baseURL, connecthttp.WithCompressors())))
}

// shareProblem is why a share can't be used, in a few words for the page,
// wrapping its cause.
type shareProblem struct {
	words string
	cause error
}

func (p *shareProblem) Error() string { return p.words }
func (p *shareProblem) Unwrap() error { return p.cause }

// LogValue is the problem as a log shows it: its words, and its cause.
func (p *shareProblem) LogValue() slog.Value {
	if p.cause == nil {
		return slog.StringValue(p.words)
	}
	return slog.StringValue(p.words + ": " + p.cause.Error())
}

// Offline is the problem of a share whose node, by name, can't be reached,
// wrapping cause.
func Offline(node string, cause error) error {
	return &shareProblem{words: node + " is offline", cause: cause}
}

// unreached is the problem of a call to node, by name, that failed with err
// with no verdict of the node's: whether one of them refused the other's
// certificate, and otherwise that the node can't be reached.
func unreached(node string, err error) error {
	if errors.Is(err, transport.ErrNotMember) {
		// The node's records lag this node's, as for a node just approved.
		return &shareProblem{words: "waiting for " + node, cause: err}
	}
	switch transport.RefusalOf(err) {
	case transport.RefusedByPeer:
		return &shareProblem{words: node + " refused this node", cause: err}
	case transport.RefusedPeer:
		return &shareProblem{words: node + "'s certificate refused", cause: err}
	}
	return Offline(node, err)
}

// nodeRefused reports whether a call that failed with err reached its node,
// which refused it, and isn't a node that wasn't ready: one that answers
// Unavailable or DeadlineExceeded is as one that doesn't answer.
func nodeRefused(err error) bool {
	e, ok := errors.AsType[*connect.Error](err)
	if !ok || !e.IsRemote() {
		return false
	}
	return e.Code() != connect.CodeUnavailable && e.Code() != connect.CodeDeadlineExceeded
}

// remoteShare is a share on another node, over one session at a time: the
// backend of the share's mount on this node.
type remoteShare struct {
	service  pbconnect.ShareServiceClient
	node     uuid.UUID
	nodeName string // what the page calls the node
	share    string // its ID
	log      *slog.Logger
	onBreak  func() // called once, as the session breaks
	// noAnswerFor and notReadyFor are the constants, but in tests.
	noAnswerFor, notReadyFor time.Duration

	// calls is the context of every call. It ends as the session breaks, or
	// the share closes, and so does every call, with EIO.
	calls    context.Context
	endCalls context.CancelFunc

	mu         sync.Mutex
	session    *remoteSession
	resumed    chan struct{} // closed once session is a new one; nil while none is opened
	files      openedFiles
	left       bool      // leave has run: a session that ends isn't resumed
	broken     error     // why the session broke, in a few words: nil while it works
	closed     bool      // close has run
	answeredAt time.Time // when the node last answered
	servedAt   time.Time // when it last opened a session, or ran a call
}

// remoteSession is a session of a remoteShare, whose mu guards it. Its
// calls are numbered in it alone.
type remoteSession struct {
	id      string
	serving string              // what it serves (ShareServiceOpenResponse.serving)
	last    uint64              // the number of the last call made
	waiting map[uint64]struct{} // the numbers of the calls that await their answers
}

var _ fileServer = (*remoteShare)(nil)

// openRemoteShare opens a session of share sh at its node, at address, with
// h, a NodeH3Client, and returns the share, whose calls end with ctx. A
// failure is a few words for the page, wrapping its cause. onBreak is
// called once the session breaks.
func openRemoteShare(ctx context.Context, h *http.Client, sh *pb.StorageShare, log *slog.Logger, onBreak func()) (*remoteShare, error) {
	calls, endCalls := context.WithCancel(ctx)
	r := &remoteShare{
		service: NewShareClient(h, "https://"+sh.GetAddress()), node: uuid.MustParse(sh.GetNodeId()), nodeName: sh.GetNodeName(), share: sh.GetId(),
		log: log.With("share", sh.GetName()), onBreak: onBreak, noAnswerFor: noAnswerFor, notReadyFor: notReadyFor,
		calls: calls, endCalls: endCalls, files: openedFiles{open: map[uint64]*openedFile{}},
	}
	sess, err := r.openSession()
	if err != nil {
		endCalls()
		return nil, openProblem(sh.GetNodeName(), err)
	}
	r.session = sess
	go r.keepAlive()
	return r, nil
}

// openSession opens a session of the share at its node.
func (r *remoteShare) openSession() (*remoteSession, error) {
	resp, err := r.service.Open(transport.WithPeer(r.calls, r.node), &pb.ShareServiceOpenRequest{ShareId: r.share})
	if err != nil {
		return nil, err
	}
	r.served()
	return &remoteSession{id: resp.GetSession(), serving: resp.GetServing(), waiting: map[uint64]struct{}{}}, nil
}

// openProblem is why a session of a share on node, by name, didn't open,
// with err, in a few words.
func openProblem(node string, err error) error {
	if refused := refusedFolder(err); refused != nil {
		return folderProblem(node, refused, "refused the share")
	}
	if !nodeRefused(err) {
		return unreached(node, err)
	}
	if notServed(err) {
		// The node's records lag this node's, as for a container just
		// placed here.
		return &shareProblem{words: "waiting for " + node, cause: err}
	}
	return &shareProblem{words: node + " refused the share", cause: err}
}

// notServed reports whether an Open that failed with err reached its node,
// which doesn't serve this node the share: it may yet, once it has read the
// cluster's records.
func notServed(err error) bool {
	code := connect.CodeOf(err)
	return nodeRefused(err) && (code == connect.CodeNotFound || code == connect.CodePermissionDenied)
}

// sessionGone reports whether a call that failed with err reached its node,
// which has no such session, and so didn't run it.
func sessionGone(err error) bool {
	return nodeRefused(err) && connect.CodeOf(err) == connect.CodeNotFound
}

// passes reports whether a call that failed with err, with no verdict of
// the node's, may succeed if sent again: neither node refused the other's
// certificate.
func passes(err error) bool {
	return !nodeRefused(err) && transport.RefusalOf(err) == transport.NotRefused
}

// keepAlive makes a call every shareKeepalive, which finds a session that
// has ended, or a node that no longer answers, until the share is broken
// or closed.
func (r *remoteShare) keepAlive() {
	tick := time.NewTicker(shareKeepalive)
	defer tick.Stop()
	for {
		select {
		case <-r.calls.Done():
			return
		case <-tick.C:
		}
		r.call(&pb.FileCallRequest{Op: pb.FileOp_FILE_OP_LSTAT, Path: "."})
	}
}

// call runs req in the share, in its session, or in the one it is resumed
// in. It fails with EIO once the session is broken or the share closed, and
// for a file that couldn't be opened again. A kernel interrupt doesn't end
// it (fileServer).
func (r *remoteShare) call(req *pb.FileCallRequest) *pb.FileCallResponse {
	if req.GetOp() == pb.FileOp_FILE_OP_RELEASE {
		defer r.released(req.GetHandle())
	}
	var o outage
	for {
		sess, sending, appendHandle, ok := r.inSession(req)
		if !ok {
			return errnoResponse(syscall.EIO)
		}
		resp, mayHaveRun, err := r.callIn(sess, sending, &o)
		switch {
		case err == nil && r.took(sess, req, resp):
			return resp
		case err == nil:
			mayHaveRun = true // the file it opened went with the session
		case !sessionGone(err):
			return errnoResponse(syscall.EIO)
		}
		r.resume(sess)
		// The one place that decides whether a call goes on to another
		// session: none that would be applied twice does.
		if mayHaveRun && !repeatable(req, appendHandle) {
			return errnoResponse(syscall.EIO)
		}
	}
}

// inSession waits until the share isn't being resumed, and returns its
// session, req as it is sent there, with the session's handle for the
// kernel's, and whether that is of a file open to append. ok is false once
// the share is broken or closed, or if the file isn't open there.
func (r *remoteShare) inSession(req *pb.FileCallRequest) (sess *remoteSession, sending *pb.FileCallRequest, appendHandle, ok bool) {
	r.mu.Lock()
	for r.resumed != nil {
		resumed := r.resumed
		r.mu.Unlock()
		select {
		case <-resumed:
		case <-r.calls.Done():
			return nil, nil, false, false
		}
		r.mu.Lock()
	}
	defer r.mu.Unlock()
	if req.GetHandle() == 0 {
		return r.session, req, false, true
	}
	f := r.files.open[req.GetHandle()]
	if f == nil || f.handle == 0 {
		return nil, nil, false, false
	}
	// A shallow copy: a WRITE's data isn't copied.
	sending = &pb.FileCallRequest{}
	req.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		sending.ProtoReflect().Set(fd, v)
		return true
	})
	sending.Handle = f.handle
	return r.session, sending, f.flags.GetAppend(), true
}

// took takes in resp, the node's answer to req, sent in sess: the file req
// opened, whose handle in resp becomes the kernel's, or the paths it
// changed (openedFiles). It is false for a file opened in a session that is
// no longer the share's.
func (r *remoteShare) took(sess *remoteSession, req *pb.FileCallRequest, resp *pb.FileCallResponse) bool {
	if resp.GetErrno() != 0 {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch req.GetOp() {
	case pb.FileOp_FILE_OP_OPEN, pb.FileOp_FILE_OP_CREATE:
		if r.session != sess {
			return false
		}
		resp.Handle = r.files.add(sess, req, resp)
	default:
		r.files.done(req)
	}
	return true
}

// released forgets the file open under fh, the kernel's handle.
func (r *remoteShare) released(fh uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.files.open, fh)
}

// errEnded is callIn's error once the share is broken or closed.
var errEnded = errors.New("storage: the share is broken or closed")

// callIn sends req in sess until the node answers it, with the same number,
// so that it runs once there, waiting between as o allows (again). A
// refusal, by the node or of its certificate, breaks the share. An error is
// errEnded, or the node's answer that sess is gone (sessionGone):
// mayHaveRun then says whether req may have run in it before: an earlier
// send had a connection to go over, to the node, and on to the services if
// they serve the share (IsCallNotSent), and its answer was lost.
func (r *remoteShare) callIn(sess *remoteSession, req *pb.FileCallRequest, o *outage) (resp *pb.FileCallResponse, mayHaveRun bool, err error) {
	number := r.number(sess)
	defer r.answered(sess, number)
	for {
		var connected atomic.Bool
		ctx := httptrace.WithClientTrace(transport.WithPeer(r.calls, r.node), &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
		})
		resp, err := r.service.Call(ctx, &pb.ShareServiceCallRequest{
			ShareId: r.share, Session: sess.id, Call: req, Number: number, Awaiting: r.awaiting(sess, number),
		})
		switch {
		case r.calls.Err() != nil:
			return nil, false, errEnded
		case err == nil && resp.GetResult() == nil:
			r.breakWith(r.lost(errors.New("storage: the node answered a call with no result")))
			return nil, false, errEnded
		case err == nil:
			r.served()
			return resp.GetResult(), false, nil
		case sessionGone(err):
			return nil, mayHaveRun, err
		case nodeRefused(err):
			r.breakWith(r.lost(err))
			return nil, false, errEnded
		case !passes(err):
			r.breakWith(unreached(r.nodeName, err))
			return nil, false, errEnded
		}
		if connected.Load() && !IsCallNotSent(err) {
			mayHaveRun = true
		}
		if !r.again(o, err) {
			return nil, false, errEnded
		}
	}
}

// lost is the problem of a share whose session can't go on, for cause.
func (r *remoteShare) lost(cause error) error {
	return &shareProblem{words: "lost the connection to " + r.nodeName, cause: cause}
}

// resume resumes the share in a new session, as gone, its session, has
// ended, unless it is resumed already. One left is broken instead.
func (r *remoteShare) resume(gone *remoteSession) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.session != gone || r.resumed != nil || r.calls.Err() != nil {
		return
	}
	if r.left {
		r.breakLocked(r.lost(errLeft))
		return
	}
	r.resumed = make(chan struct{})
	go r.reopen(gone)
}

// errLeft is why a share no longer wanted isn't resumed.
var errLeft = errors.New("storage: its session ended, and no container is to use it any more")

// leave tells the share that its containers are to stop, or have: its calls
// go on in its session, but a session that has ended isn't resumed. A call
// that waited for that would hold up its container's stop, and in vain once
// a Synced folder is in another node's charge.
func (r *remoteShare) leave() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.left = true
	if r.resumed != nil {
		r.breakLocked(r.lost(errLeft))
	}
}

// reopen opens a session that serves what gone did, opens every file open
// again in it, and makes it the share's. A session that ends meanwhile, as
// its server restarts once more, is followed by another. The share breaks
// if its node serves something else, or refuses it, or isn't ready in time
// (again).
func (r *remoteShare) reopen(gone *remoteSession) {
	var o outage
	for {
		sess, err := r.openSession()
		switch {
		case r.calls.Err() != nil:
			if err == nil {
				r.endSession(sess)
			}
			return
		case err == nil && sess.serving != gone.serving:
			r.breakWith(r.lost(fmt.Errorf("storage: the session served %s, and a new one %s", gone.serving, sess.serving)))
			r.endSession(sess)
			return
		case err == nil:
			if err = r.reopenFiles(sess, &o); err == nil {
				return
			}
			if !sessionGone(err) {
				r.endSession(sess)
				return
			}
		case !passes(err) && !notServed(err):
			r.breakWith(openProblem(r.nodeName, err))
			return
		}
		if !r.again(&o, err) {
			return
		}
	}
}

// reopenFiles opens every file open again in sess, and makes sess the
// share's session, which the calls waiting go on in. Its errors are
// callIn's.
func (r *remoteShare) reopenFiles(sess *remoteSession, o *outage) error {
	for {
		r.mu.Lock()
		f := r.files.elsewhere(sess)
		if f == nil {
			defer r.mu.Unlock()
			if r.calls.Err() != nil {
				return errEnded
			}
			r.session = sess
			close(r.resumed)
			r.resumed = nil
			r.log.Info("storage: a share's session ended, as its server restarts, and was resumed", "files", len(r.files.open))
			return nil
		}
		path := f.path
		r.mu.Unlock()
		handle, err := r.reopenFile(sess, f, path, o)
		if err != nil {
			return err
		}
		if handle == 0 {
			r.log.Warn("storage: a file open as its share's server restarted can't be opened again: calls on it fail", "path", path)
		}
		r.mu.Lock()
		f.session, f.handle = sess, handle
		r.mu.Unlock()
	}
}

// reopenFile opens f, at path now, in sess, and returns its handle there: 0
// if it doesn't open, or path is another file's now. Its errors are
// callIn's.
func (r *remoteShare) reopenFile(sess *remoteSession, f *openedFile, path string, o *outage) (uint64, error) {
	if path == "" {
		return 0, nil
	}
	resp, _, err := r.callIn(sess, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_OPEN, Path: path, Flags: f.flags}, o)
	if err != nil || resp.GetErrno() != 0 {
		return 0, err
	}
	if f.is(resp.GetFileId()) {
		return resp.GetHandle(), nil
	}
	_, _, err = r.callIn(sess, &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_RELEASE, Handle: resp.GetHandle()}, o)
	return 0, err
}

// outage is what a call, or a resume, has met of its node's not serving it:
// since when, by its failures, the node hasn't answered, and since when it
// hasn't served the share.
type outage struct{ silent, unready time.Time }

// again waits before another try at what failed with err, and reports
// whether there is to be one: not once the share is broken or closed, which
// it breaks once the node hasn't answered for noAnswerFor, or, though it
// answers, hasn't served the share for notReadyFor. Either counts from the
// first failure since the node last did, for any call. Only a failure of
// the connection, or an answer, counts anew so: a call that fails on this
// node, as one it can't encode, fails after noAnswerFor, whatever the other
// calls do.
func (r *remoteShare) again(o *outage, err error) bool {
	now := time.Now()
	e, ok := errors.AsType[*connect.Error](err)
	answered := ok && e.IsRemote()
	renews := answered || connectionLost(err)
	r.mu.Lock()
	if answered {
		r.answeredAt = now
	}
	if o.silent.IsZero() || answered || renews && r.answeredAt.After(o.silent) {
		o.silent = now
	}
	if o.unready.IsZero() || renews && r.servedAt.After(o.unready) {
		o.unready = now
	}
	r.mu.Unlock()
	giveUp, why := o.silent.Add(r.noAnswerFor), fmt.Sprintf("no answer for %v", r.noAnswerFor)
	if at := o.unready.Add(r.notReadyFor); at.Before(giveUp) {
		giveUp, why = at, fmt.Sprintf("not ready for %v", r.notReadyFor)
	}
	select {
	case <-r.calls.Done():
		return false
	case <-time.After(min(retryPause, time.Until(giveUp))):
	}
	if time.Now().Before(giveUp) {
		return true
	}
	r.breakWith(openProblem(r.nodeName, fmt.Errorf("%s: %w", why, err)))
	return false
}

// connectionLost reports whether a call that failed with err, with no
// verdict of the node's, lost its connection to the node, or its time.
func connectionLost(err error) bool {
	code := connect.CodeOf(err)
	return code == connect.CodeUnavailable || code == connect.CodeDeadlineExceeded
}

// served records that the node has opened a session, or run a call, now.
func (r *remoteShare) served() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.answeredAt = time.Now()
	r.servedAt = r.answeredAt
}

// number numbers a call in sess, which awaits its answer until answered.
func (r *remoteShare) number(sess *remoteSession) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	sess.last++
	sess.waiting[sess.last] = struct{}{}
	return sess.last
}

// answered marks call number of sess as answered.
func (r *remoteShare) answered(sess *remoteSession, number uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(sess.waiting, number)
}

// awaiting returns the numbers below number of the calls of sess that await
// their answers: every other call numbered below has its answer.
func (r *remoteShare) awaiting(sess *remoteSession, number uint64) []uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	var awaiting []uint64
	for n := range sess.waiting {
		if n < number {
			awaiting = append(awaiting, n)
		}
	}
	return awaiting
}

// breakWith breaks the session, as problem says, unless it is broken
// already or the share closed: every call waiting ends at once.
func (r *remoteShare) breakWith(problem error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.breakLocked(problem)
}

// breakLocked is breakWith. r.mu is held.
func (r *remoteShare) breakLocked(problem error) {
	if r.broken != nil || r.calls.Err() != nil {
		return
	}
	r.broken = problem
	r.log.Warn("storage: a share's session broke: "+problem.Error(), "err", errors.Unwrap(problem))
	r.endCalls()
	r.onBreak()
}

func (r *remoteShare) problem() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.broken
}

// close ends every call, and the keepalive, and, unless the session is
// broken, has the node end it, closing the files opened in it, without
// waiting for its answer: a node that doesn't answer gives the session up
// once it goes unused.
func (r *remoteShare) close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	r.endCalls()
	if r.broken == nil {
		go r.endSession(r.session)
	}
	return nil
}

// endSession has the node end sess, within shareCloseTimeout, and logs a
// failure: the node gives the session up in time all the same.
func (r *remoteShare) endSession(sess *remoteSession) {
	ctx, cancel := context.WithTimeout(transport.WithPeer(context.Background(), r.node), shareCloseTimeout)
	defer cancel()
	if _, err := r.service.Close(ctx, &pb.ShareServiceCloseRequest{ShareId: r.share, Session: sess.id}); err != nil {
		r.log.Info("storage: a share's node didn't end a session no longer used", "err", err)
	}
}
