package storage

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/transport"
)

// A share on another node is mounted over one session (ShareServer.Open),
// whose calls go to that node over HTTP/3. No timer cuts a call off: it
// lasts as long as the node takes, while the connection lives, and QUIC
// finds a node gone (transport.QUICConfig). A call whose connection fails
// is sent again, with its number, so the node runs it once, for retryFor
// from its first failure since the node last answered a call of the
// session: a brief blip does no harm, nor do several, the node answering
// between them. Then the call fails with EIO, and the session is broken:
// the share is mounted afresh, once its containers have let go of it. A session the node has ended, as it
// does when it restarts, is broken at once. A keepalive call every
// shareKeepalive finds either while no container calls.
const (
	retryFor       = 30 * time.Second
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

// remoteShare is a share on another node, over one session: the backend of
// the share's mount on this node.
type remoteShare struct {
	service  pbconnect.ShareServiceClient
	node     uuid.UUID
	nodeName string // what the page calls the node
	share    string // its ID
	session  string
	log      *slog.Logger
	onBreak  func()        // called once, as the session breaks
	retryFor time.Duration // retryFor, but in tests

	// calls is the context of every call. It ends as the session breaks, or
	// the share closes, and so does every call, with EIO.
	calls    context.Context
	endCalls context.CancelFunc

	mu         sync.Mutex
	broken     error               // why the session broke, in a few words: nil while it works
	closed     bool                // close has run
	last       uint64              // the number of the last call made
	waiting    map[uint64]struct{} // the numbers of the calls that await their answers
	answeredAt time.Time           // when the node last answered a call
}

var _ fileServer = (*remoteShare)(nil)

// openRemoteShare opens a session of share sh at its node, at address, with
// h, a NodeH3Client, and returns the share, whose calls end with ctx. A
// failure is a few words for the page, wrapping its cause. onBreak is
// called once the session breaks.
func openRemoteShare(ctx context.Context, h *http.Client, sh *pb.StorageShare, log *slog.Logger, onBreak func()) (*remoteShare, error) {
	node := uuid.MustParse(sh.GetNodeId())
	service := NewShareClient(h, "https://"+sh.GetAddress())
	resp, err := service.Open(transport.WithPeer(ctx, node), &pb.ShareServiceOpenRequest{ShareId: sh.GetId()})
	if err != nil {
		return nil, openProblem(sh.GetNodeName(), err)
	}
	calls, endCalls := context.WithCancel(ctx)
	r := &remoteShare{
		service: service, node: node, nodeName: sh.GetNodeName(), share: sh.GetId(), session: resp.GetSession(),
		log: log.With("share", sh.GetName()), onBreak: onBreak, retryFor: retryFor,
		calls: calls, endCalls: endCalls, waiting: map[uint64]struct{}{},
	}
	go r.keepAlive()
	return r, nil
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
	switch connect.CodeOf(err) {
	case connect.CodeNotFound, connect.CodePermissionDenied:
		// The node's records lag this node's, as for a container just
		// placed here.
		return &shareProblem{words: "waiting for " + node, cause: err}
	}
	return &shareProblem{words: node + " refused the share", cause: err}
}

// keepAlive makes a call every shareKeepalive, which breaks the session if
// the node no longer answers, or has ended it, until the share is broken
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

// call runs req in the share, in the session. A call whose connection
// failed is sent again, with its number, for retryFor from its first
// failure since the node last answered a call; then, or after a refusal, by
// the node or of its certificate (unreached), the session breaks, and the
// call fails with EIO, as every call does once the session is broken or the
// share closed. A kernel interrupt doesn't end it (fileServer). Only a
// failure of the connection renews the retries, once the node has answered
// since they began: a call that fails on this node, as one it can't encode,
// fails after retryFor, whatever the other calls do.
func (r *remoteShare) call(req *pb.FileCallRequest) *pb.FileCallResponse {
	number := r.number()
	defer r.answered(number)
	var failedFrom, giveUp time.Time // the first failure since the node last answered, and retryFor after it
	for {
		resp, err := r.service.Call(transport.WithPeer(r.calls, r.node), &pb.ShareServiceCallRequest{
			ShareId: r.share, Session: r.session, Call: req, Number: number, Awaiting: r.awaiting(number),
		})
		switch {
		case r.calls.Err() != nil:
			return errnoResponse(syscall.EIO)
		case err == nil && resp.GetResult() == nil:
			r.breakWith(&shareProblem{words: "lost the connection to " + r.nodeName, cause: errors.New("storage: the node answered a call with no result")})
			return errnoResponse(syscall.EIO)
		case err == nil:
			r.heardFrom()
			return resp.GetResult()
		case nodeRefused(err):
			// The session has ended: the node restarted, or no longer
			// serves this node the share.
			r.breakWith(&shareProblem{words: "lost the connection to " + r.nodeName, cause: err})
			return errnoResponse(syscall.EIO)
		case transport.RefusalOf(err) != transport.NotRefused:
			r.breakWith(unreached(r.nodeName, err))
			return errnoResponse(syscall.EIO)
		}
		if giveUp.IsZero() || (connectionLost(err) && r.answeredSince(failedFrom)) {
			failedFrom = time.Now()
			giveUp = failedFrom.Add(r.retryFor)
		}
		select {
		case <-r.calls.Done():
			return errnoResponse(syscall.EIO)
		case <-time.After(min(retryPause, time.Until(giveUp))):
		}
		if !time.Now().Before(giveUp) {
			r.breakWith(Offline(r.nodeName, fmt.Errorf("no answer for %v: %w", r.retryFor, err)))
			return errnoResponse(syscall.EIO)
		}
	}
}

// connectionLost reports whether a call that failed with err, with no
// verdict of the node's, lost its connection to the node, or its time.
func connectionLost(err error) bool {
	code := connect.CodeOf(err)
	return code == connect.CodeUnavailable || code == connect.CodeDeadlineExceeded
}

// heardFrom records that the node has answered a call, now.
func (r *remoteShare) heardFrom() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.answeredAt = time.Now()
}

// answeredSince reports whether the node has answered a call since t.
func (r *remoteShare) answeredSince(t time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.answeredAt.After(t)
}

// number numbers a call, which awaits its answer until answered.
func (r *remoteShare) number() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.last++
	r.waiting[r.last] = struct{}{}
	return r.last
}

// answered marks call number as answered.
func (r *remoteShare) answered(number uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.waiting, number)
}

// awaiting returns the numbers below number of the calls that await their
// answers: every other call numbered below has its answer.
func (r *remoteShare) awaiting(number uint64) []uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	var awaiting []uint64
	for n := range r.waiting {
		if n < number {
			awaiting = append(awaiting, n)
		}
	}
	return awaiting
}

func errnoResponse(errno syscall.Errno) *pb.FileCallResponse {
	return &pb.FileCallResponse{Errno: uint32(errno)}
}

// breakWith breaks the session, as problem says, unless it is broken
// already or the share closed: every call waiting ends at once.
func (r *remoteShare) breakWith(problem error) {
	r.mu.Lock()
	defer r.mu.Unlock()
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
		go r.endSession()
	}
	return nil
}

// endSession has the node end the session, within shareCloseTimeout, and
// logs a failure: the node gives the session up in time all the same.
func (r *remoteShare) endSession() {
	ctx, cancel := context.WithTimeout(transport.WithPeer(context.Background(), r.node), shareCloseTimeout)
	defer cancel()
	if _, err := r.service.Close(ctx, &pb.ShareServiceCloseRequest{ShareId: r.share, Session: r.session}); err != nil {
		r.log.Info("storage: a share's node didn't end the session as it was unmounted", "err", err)
	}
}
