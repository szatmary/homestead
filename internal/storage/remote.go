package storage

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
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

// A file operation in a folder on another node (the paired storage design,
// 5.6) is tried again while its storage node doesn't answer, or the hold is
// lost, for RetryFor in all, each attempt for at most AttemptTimeout: a brief
// blip does no harm. Then the operation fails with EIO.
const (
	RetryFor       = 30 * time.Second
	AttemptTimeout = 10 * time.Second
)

const (
	// quicWait is how long a Hold over QUIC may take to answer before the
	// hold goes over TCP instead.
	quicWait = 5 * time.Second
	// retryPause is the pause before a hold, or a file operation, that
	// failed is tried again.
	retryPause = time.Second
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

// nodeClients are the storage-client's clients of other nodes, over QUIC and
// over HTTP/2 on TCP, which every remote shares.
type nodeClients struct{ quic, tcp *http.Client }

func newNodeClients(d transport.Dialer, cert transport.CertSource, verify transport.PeerVerifier) *nodeClients {
	return &nodeClients{quic: transport.NodeH3Client(d, cert, verify), tcp: transport.NodeClient(d, cert, verify)}
}

// NewServiceClient returns a client of the StorageService at baseURL, called
// with h. Every StorageService client is made here, so that none uses
// compression: on a Pi, the CPU is what's short.
func NewServiceClient(h *http.Client, baseURL string) pbconnect.StorageServiceClient {
	return pbconnect.NewStorageServiceClient(connect.NewClient(connecthttp.NewTransport(h, baseURL, connecthttp.WithCompressors())))
}

// holdStatus is how a remote's hold on its record stands.
type holdStatus struct {
	state  pb.StorageMountState // READY while held, its grace included
	holder string               // while WAITING, the node that holds the record
	detail string               // why it isn't held, if it isn't, or why its stream broke
	// generation counts the holds granted anew: under each, the files opened
	// under the one before are closed. A hold resumed after its stream broke
	// keeps its generation, and its files.
	generation uint64
	// brokenAt is when the hold's stream was seen to break, while it is
	// resumed; zero while the stream lasts. The storage node keeps the hold
	// for holdGrace, and the hold is READY till then (ended, lapse).
	brokenAt time.Time
	overTCP  bool // the hold goes over TCP: UDP doesn't get through
}

// remote is a node's hold on a record that another node keeps, and the file
// operations in its folders, which go over that hold.
type remote struct {
	clients   *nodeClients
	log       *slog.Logger
	container string
	record    uuid.UUID
	node      uuid.UUID // the storage node

	// calls is the context each file operation's attempts are made under. It
	// ends once the remote stops (stop), and so does every operation.
	calls    context.Context
	endCalls context.CancelFunc

	mu      sync.Mutex
	address string
	paths   []string
	again   context.CancelFunc // ends the current attempt, to hold the record again
	st      holdStatus
	service pbconnect.StorageServiceClient // the hold's, while held
	changed chan struct{}                  // closed, and replaced, at every change
}

func newRemote(clients *nodeClients, log *slog.Logger, container string, record, node uuid.UUID, address string, paths []string) *remote {
	calls, endCalls := context.WithCancel(context.Background())
	return &remote{
		clients: clients, log: log, container: container, record: record, node: node,
		calls: calls, endCalls: endCalls,
		address: address, paths: paths,
		st:      holdStatus{state: pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, detail: "no answer yet"},
		changed: make(chan struct{}),
	}
}

// stop ends every file operation, and any made after, with EIO at once:
// those waiting for the hold, or between attempts, and the attempt each is
// making. The record stays held until run ends. The storage-client stops its
// remotes as it stops, before it waits for its mounts to end, which a call
// waiting on a storage node that doesn't answer would hold up until RetryFor.
// Nothing needs the calls by then: systemd stops every container bound to
// the client first. run stops the remote as it returns, too.
func (r *remote) stop() { r.endCalls() }

func (r *remote) status() holdStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.st
}

// changes returns a channel that closes at the next change of the status.
func (r *remote) changes() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.changed
}

// signal closes changed and replaces it. Called with r.mu held.
func (r *remote) signal() {
	close(r.changed)
	r.changed = make(chan struct{})
}

// retarget sets where the storage node is, and which paths to hold. Other
// paths end the hold, and the record is held again with them; the next hold
// goes to the address.
func (r *remote) retarget(address string, paths []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.address = address
	if slices.Equal(paths, r.paths) {
		return
	}
	r.paths = paths
	r.st = holdStatus{state: pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, detail: "holding it again for other paths", generation: r.st.generation, overTCP: r.st.overTCP}
	r.service = nil
	r.signal()
	if r.again != nil {
		r.again()
	}
}

// run holds the record until ctx ends, and then stops the remote, and lets
// the record go (release). A hold that ends, or fails, is tried again after
// retryPause; one ended by retarget at once.
func (r *remote) run(ctx context.Context) {
	defer func() {
		r.stop()
		r.mu.Lock()
		r.service = nil
		r.signal()
		r.mu.Unlock()
		r.release()
	}()
	for ctx.Err() == nil {
		attempt, cancel := context.WithCancel(ctx)
		r.mu.Lock()
		r.again = cancel
		address, paths := r.address, r.paths
		r.mu.Unlock()
		r.hold(attempt, address, paths)
		retargeted := attempt.Err() != nil
		cancel()
		if !retargeted {
			select {
			case <-ctx.Done():
			case <-time.After(retryPause):
			}
		}
	}
}

// hold holds the record at address, with paths, until the hold ends, or ctx
// does. Once the record has been held, it asks to resume that hold, whose
// stream may have broken.
func (r *remote) hold(ctx context.Context, address string, paths []string) {
	ctx = transport.WithPeer(ctx, r.node)
	req := &pb.StorageServiceHoldRequest{RecordId: r.record.String(), Paths: paths, Resume: r.status().generation > 0}
	stream, resp, service, err := r.open(ctx, address, req)
	if err != nil {
		r.ended(ctx, err, false)
		return
	}
	defer r.close(stream)
	held := false
	for {
		switch {
		case resp.GetHeld():
			held = true
			r.update(ctx, func(st *holdStatus) {
				generation := st.generation
				if !resp.GetResumed() {
					generation++
				}
				*st = holdStatus{state: pb.StorageMountState_STORAGE_MOUNT_STATE_READY, generation: generation, overTCP: st.overTCP}
				r.service = service
			})
		case resp.GetWaitingFor() != "":
			r.update(ctx, func(st *holdStatus) {
				*st = holdStatus{state: pb.StorageMountState_STORAGE_MOUNT_STATE_WAITING, holder: resp.GetWaitingFor(), generation: st.generation, overTCP: st.overTCP}
			})
		default:
			r.ended(ctx, errors.New("storage: the storage node answered Hold with neither held nor waiting_for"), held)
			return
		}
		if resp, err = stream.Receive(); err != nil {
			r.ended(ctx, err, held)
			return
		}
	}
}

// open opens a Hold stream to address: over QUIC if it answers within
// quicWait, otherwise over TCP. It returns the stream, its first answer, and
// the service it is on. The stream lasts until ctx ends.
func (r *remote) open(ctx context.Context, address string, req *pb.StorageServiceHoldRequest) (pbconnect.StorageServiceHoldClientStream, *pb.StorageServiceHoldResponse, pbconnect.StorageServiceClient, error) {
	overQUIC, stopQUIC := context.WithCancelCause(ctx)
	slow := time.AfterFunc(quicWait, func() { stopQUIC(fmt.Errorf("storage: no answer over QUIC within %v", quicWait)) })
	service := NewServiceClient(r.clients.quic, "https://"+address)
	stream, first, quicErr := r.openHold(overQUIC, service, req)
	inTime := slow.Stop()
	if inTime && answered(quicErr) {
		r.update(ctx, func(st *holdStatus) { st.overTCP = false })
		return stream, first, service, quicErr
	}
	stopQUIC(nil)
	if ctx.Err() != nil {
		// The attempt was ended, by retarget or by run's end.
		if quicErr == nil {
			r.close(stream)
		}
		return stream, nil, nil, context.Cause(ctx)
	}
	if !inTime {
		if quicErr == nil {
			// It answered just as quicWait passed: too late.
			r.close(stream)
		}
		quicErr = context.Cause(overQUIC)
	}
	// HTTP/3 shares a dial among the calls to a node, and lets it run on
	// after the call that began it gives up, keeping its failure for the
	// next call. Drop it, so the next Hold tries QUIC afresh.
	r.clients.quic.CloseIdleConnections()
	service = NewServiceClient(r.clients.tcp, "https://"+address)
	stream, first, err := r.openHold(ctx, service, req)
	if answered(err) {
		r.useTCP(ctx, address, quicErr)
	}
	return stream, first, service, err
}

// openHold opens a Hold stream over service, and returns it with its first
// answer. A stream that gives none is closed.
func (r *remote) openHold(ctx context.Context, service pbconnect.StorageServiceClient, req *pb.StorageServiceHoldRequest) (pbconnect.StorageServiceHoldClientStream, *pb.StorageServiceHoldResponse, error) {
	stream, err := service.Hold(ctx, req)
	if err != nil {
		return stream, nil, err
	}
	first, err := stream.Receive()
	if err != nil {
		r.close(stream)
		return stream, nil, err
	}
	return stream, first, nil
}

// close closes stream, whose outcome stands whatever closing it does.
func (r *remote) close(stream pbconnect.StorageServiceHoldClientStream) {
	if err := stream.Close(); err != nil {
		r.log.Debug("storage: a Hold stream did not close; its outcome stands", "container", r.container, "err", err)
	}
}

// answered reports whether a call that returned err reached its node: it
// succeeded, or the node refused it.
func answered(err error) bool {
	if err == nil {
		return true
	}
	e, ok := errors.AsType[*connect.Error](err)
	return ok && e.IsRemote()
}

// useTCP records that the hold goes over TCP, because QUIC failed with
// quicErr, and says so when it starts to.
func (r *remote) useTCP(ctx context.Context, address string, quicErr error) {
	switched := false
	r.update(ctx, func(st *holdStatus) {
		switched = !st.overTCP
		st.overTCP = true
	})
	if !switched {
		return
	}
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		panic("storage: the address " + address + ", which Sync accepted, names no port: " + err.Error())
	}
	r.log.Warn("storage traffic to "+address+" uses TCP: UDP "+port+" doesn't get through", "container", r.container, "err", quicErr)
}

// release tells the storage node, once run has stopped, that this node lets
// the record go, if it ever held it: the storage node then ends the hold at
// once, rather than keep it for a Hold to resume (holdGrace). It gives up
// after holdGrace, by when the storage node has ended the hold itself.
func (r *remote) release() {
	r.mu.Lock()
	address, st := r.address, r.st
	r.mu.Unlock()
	if st.generation == 0 {
		return
	}
	h := r.clients.quic
	if st.overTCP {
		h = r.clients.tcp
	}
	ctx, cancel := context.WithTimeout(transport.WithPeer(context.Background(), r.node), holdGrace)
	defer cancel()
	if _, err := NewServiceClient(h, "https://"+address).Release(ctx, &pb.StorageServiceReleaseRequest{RecordId: r.record.String()}); err != nil {
		r.log.Info("storage: the storage node didn't hear the record let go: it lets it go "+holdGrace.String()+" after the hold's stream ended", "container", r.container, "err", err)
	}
}

// update changes the status with change, unless ctx, the attempt's, has
// ended: a status from an attempt retarget ended is stale.
func (r *remote) update(ctx context.Context, change func(st *holdStatus)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	change(&r.st)
	r.signal()
}

// ended records the end of an attempt with err, after the record was held if
// wasHeld. The status says it in a few words (holdOutcome); err itself is
// logged as the hold starts to fail, which, unlike a storage node that is
// away or not ready, nothing but a fix ends. A hold whose stream breaks, or
// whose resuming gets no answer, which leaves it OFFLINE, stays READY for
// holdGrace from the break, as the storage node keeps it: its container runs
// on, its file operations waiting for the hold (lapse).
func (r *remote) ended(ctx context.Context, err error, wasHeld bool) {
	state, detail := holdOutcome(err, wasHeld)
	failing := false
	r.update(ctx, func(st *holdStatus) {
		failing = state == pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED && (st.state != state || st.detail != detail)
		next := holdStatus{state: state, detail: detail, generation: st.generation, overTCP: st.overTCP}
		if state == pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE && st.state == pb.StorageMountState_STORAGE_MOUNT_STATE_READY {
			next.state, next.brokenAt = st.state, st.brokenAt
			if next.brokenAt.IsZero() {
				next.brokenAt = time.Now()
				time.AfterFunc(holdGrace, func() { r.lapse(next.brokenAt) })
			}
		}
		*st = next
		r.service = nil
	})
	if failing {
		r.log.Warn("storage: a hold failed: "+detail, "container", r.container, "err", err)
	}
}

// lapse ends the grace of the hold whose stream broke at brokenAt, unless a
// Hold has resumed it since, or it ended otherwise: it is OFFLINE, as its
// stream broke, or its resuming last failed.
func (r *remote) lapse(brokenAt time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.st.state != pb.StorageMountState_STORAGE_MOUNT_STATE_READY || !r.st.brokenAt.Equal(brokenAt) {
		return
	}
	r.st.state, r.st.brokenAt = pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, time.Time{}
	r.signal()
}

// holdOutcome is the state of a hold that ended with err, and its detail, a
// few words for the page. A storage node that refuses the hold as not
// assigned has records that lag the assignment, or the record's: the hold
// waits, as for one unprepared.
func holdOutcome(err error, wasHeld bool) (pb.StorageMountState, string) {
	if errors.Is(err, io.EOF) {
		return pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, "the storage node ended the hold"
	}
	e, ok := errors.AsType[*connect.Error](err)
	if !ok || !e.IsRemote() {
		return pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, "no answer"
	}
	switch e.Code() {
	case connect.CodeUnavailable:
		return pb.StorageMountState_STORAGE_MOUNT_STATE_OFFLINE, "not ready"
	case connect.CodePermissionDenied:
		return pb.StorageMountState_STORAGE_MOUNT_STATE_UNPREPARED, "not granted yet"
	case connect.CodeNotFound:
		return pb.StorageMountState_STORAGE_MOUNT_STATE_MISSING, "a folder is gone"
	case connect.CodeFailedPrecondition:
		if !wasHeld {
			return pb.StorageMountState_STORAGE_MOUNT_STATE_UNPREPARED, "not prepared"
		}
		return pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, "the storage node ended the hold"
	}
	return pb.StorageMountState_STORAGE_MOUNT_STATE_FAILED, "the storage node refused it"
}

// errStopped is why a file operation fails at once once the remote has
// stopped (stop).
var errStopped = errors.New("storage: the mount has stopped")

// awaitHold returns the service of the hold, once the record is held, or an
// error if giveUp passes, or the remote stops, first.
func (r *remote) awaitHold(giveUp time.Time) (pbconnect.StorageServiceClient, error) {
	for {
		r.mu.Lock()
		service, changed := r.service, r.changed
		r.mu.Unlock()
		switch {
		case r.calls.Err() != nil:
			return nil, errStopped
		case service != nil:
			return service, nil
		}
		select {
		case <-changed:
		case <-r.calls.Done():
		case <-time.After(time.Until(giveUp)):
			return nil, fmt.Errorf("storage: not held within %v", RetryFor)
		}
	}
}

// retryable reports whether a call that failed with err may succeed if
// tried again: its node didn't answer, wasn't ready, or doesn't see this
// node's hold, which is held again.
func retryable(err error) bool {
	e, ok := errors.AsType[*connect.Error](err)
	if !ok || !e.IsRemote() {
		return true
	}
	switch e.Code() {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodePermissionDenied:
		return true
	}
	return false
}

// call runs req, a file operation, in the record's folder over the hold. It
// waits for the hold, and tries again after a failure that retryable allows,
// for RetryFor in all; then, or after any other failure, or once the remote
// has stopped (stop), the operation fails with EIO. A kernel interrupt
// doesn't end it (fileServer).
func (r *remote) call(req *pb.StorageServiceCallRequest) *pb.StorageServiceCallResponse {
	giveUp := time.Now().Add(RetryFor)
	for {
		service, err := r.awaitHold(giveUp)
		if err == nil {
			attempt, cancel := context.WithTimeout(transport.WithPeer(r.calls, r.node), min(AttemptTimeout, time.Until(giveUp)))
			var resp *pb.StorageServiceCallResponse
			resp, err = service.Call(attempt, req)
			cancel()
			if err == nil {
				return resp
			}
			if !retryable(err) {
				r.log.Warn("storage: a file operation failed", "container", r.container, "folder", req.GetFolder(), "op", req.GetOp(), "err", err)
				return errnoResponse(syscall.EIO)
			}
		}
		// Once the remote has stopped, both the wait for the hold
		// (errStopped) and an attempt the stop ended (cancelled, which
		// retryable allows) end here.
		select {
		case <-r.calls.Done():
			return errnoResponse(syscall.EIO)
		case <-time.After(min(retryPause, time.Until(giveUp))):
		}
		if !time.Now().Before(giveUp) {
			r.log.Debug("storage: a file operation failed for "+RetryFor.String(), "container", r.container, "folder", req.GetFolder(), "op", req.GetOp(), "err", err)
			return errnoResponse(syscall.EIO)
		}
	}
}

func errnoResponse(errno syscall.Errno) *pb.StorageServiceCallResponse {
	return &pb.StorageServiceCallResponse{Errno: uint32(errno)}
}

// folder is the fileServer of the record's folder for path.
func (r *remote) folder(path string) fileServer { return remoteFolder{r: r, path: path} }

// remoteFolder is a record's folder on another node.
type remoteFolder struct {
	r    *remote
	path string
}

func (f remoteFolder) call(req *pb.StorageServiceCallRequest) *pb.StorageServiceCallResponse {
	req.RecordId, req.Folder = f.r.record.String(), f.path
	return f.r.call(req)
}
