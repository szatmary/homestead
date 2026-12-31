package membership

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/failurelog"
	"github.com/szatmary/homestead/internal/transport"
)

// Runner exchanges heartbeats for a Table: it calls every peer whose address
// the table knows, and answers the peers that call it. Each heartbeat it sends
// or answers with is the Report of this node's Status, from the table's node,
// with its clock's time and the table's KnownAddrs. It never sends the
// Status's Priority.
//
// A peer's heartbeat that reports a container in a state this build does not
// know, a newer build's, is observed without that container's status
// (decodeHeartbeat), and the Runner logs it at Warn, once until it changes.
type Runner struct {
	table   *Table
	clock   clock.Clock
	port    uint16 // this node's port, which its heartbeats carry
	clients func(addr string) pbconnect.PeerServiceClient
	status  func() Status
	heard   func(level uint32) // see NewRunner
	log     *slog.Logger
	// unknownValues logs, by peer, the values its heartbeats carry that this
	// build does not know (noteUnknownValues).
	unknownValues *failurelog.Log[uuid.UUID]
}

// NewRunner returns a Runner for table t, whose node listens on port, which
// its heartbeats carry. clients returns the client for a peer's address,
// host:port; the daemon builds it on transport.NodeClient.
// status returns this node's Status for each heartbeat, and is called from
// several goroutines at once. heard is called with the cluster's data level as
// each heartbeat of a peer reports it, before the table records the
// heartbeat, so that a node that was off as the level rose knows it before it
// chooses a leader, or a store peer, by what the peer says; it too is called
// from several goroutines at once. c must be the table's clock, or NewRunner
// panics: a heartbeat's Wall and the table's LastSeen are compared. A port of
// 0 names none, and NewRunner panics.
func NewRunner(t *Table, c clock.Clock, port uint16, clients func(addr string) pbconnect.PeerServiceClient, status func() Status, heard func(level uint32), log *slog.Logger) *Runner {
	if c != t.clock {
		panic("membership: NewRunner: the Runner's clock is not its table's")
	}
	if port == 0 {
		panic("membership: NewRunner: port 0 names no port")
	}
	return &Runner{
		table: t, clock: c, port: port, clients: clients, status: status, heard: heard, log: log,
		unknownValues: failurelog.New[uuid.UUID](log, slog.LevelWarn, "peer"),
	}
}

// Run sends heartbeats until ctx ends. It runs one goroutine for each address
// the table knows, which calls that peer at once and then every Interval; the
// goroutine stops when the table forgets the peer, and starts again at the new
// address when the address changes. Every Interval it also sweeps the table,
// so that a peer that has gone down fires OnChange, and a level the table
// presumes ends DownAfter from Run's start (Table.PresumeLevel).
//
// A call the peer has not answered within DownAfter, by the Runner's clock, is
// cancelled and fails as timed out; the goroutine carries on.
//
// A failed call is logged when a peer starts failing, fails in a new way, or
// recovers, never on every call, and the peer is not observed. The exception
// is a peer refusing this node as removed: Run then stops every goroutine and
// returns an error wrapping transport.ErrRemoved. Otherwise Run returns
// ctx.Err() once ctx ends and every goroutine has exited.
func (r *Runner) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()

	r.table.listen()
	sweep := r.clock.NewTicker(Interval)
	defer sweep.Stop()
	removed := make(chan error, 1)
	callers := map[uuid.UUID]*caller{}
	for {
		addrsChanged := r.table.AddrsChanged()
		r.reconcile(ctx, callers, &wg, removed)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-removed:
			return err
		case <-sweep.C():
			r.table.sweep()
		case <-addrsChanged:
		}
	}
}

// caller is the goroutine that heartbeats one peer at one address.
type caller struct {
	addr string
	stop context.CancelFunc
}

// reconcile stops the callers of peers that the table no longer knows at the
// same address, and starts one for every known address that has none.
func (r *Runner) reconcile(ctx context.Context, callers map[uuid.UUID]*caller, wg *sync.WaitGroup, removed chan<- error) {
	known := r.table.KnownAddrs()
	want := make(map[uuid.UUID]string, len(known))
	for _, p := range known {
		want[p.ID] = p.Addr
	}
	for id, c := range callers {
		if want[id] != c.addr {
			c.stop()
			delete(callers, id)
		}
	}
	for _, p := range known {
		if callers[p.ID] != nil {
			continue
		}
		peerCtx, stop := context.WithCancel(ctx)
		callers[p.ID] = &caller{addr: p.Addr, stop: stop}
		wg.Go(func() { r.heartbeats(peerCtx, p, removed) })
	}
}

// heartbeats calls peer p at once and then every Interval until ctx ends, or
// until p refuses this node as removed, which it reports on removed.
func (r *Runner) heartbeats(ctx context.Context, p PeerAddr, removed chan<- error) {
	client := r.clients(p.Addr)
	tick := r.clock.NewTicker(Interval)
	defer tick.Stop()
	failing := "" // the kind of the failure under way, if any
	for {
		err := r.call(ctx, p, client)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, transport.ErrRemoved) {
			select {
			case removed <- fmt.Errorf("membership: node %s at %s refused this node: %w", p.ID, p.Addr, err):
			default: // another peer has reported it already
			}
			return
		}
		failing = r.logTransition(p, failing, err)
		select {
		case <-ctx.Done():
			return
		case <-tick.C():
		}
	}
}

var (
	// errBadReply means a peer's reply was not a valid heartbeat of its own.
	errBadReply = errors.New("membership: bad heartbeat reply")
	// errCallTimeout means a peer did not answer a heartbeat within DownAfter.
	errCallTimeout = errors.New("membership: heartbeat call timed out")
)

// call sends this node's heartbeat to peer p at p.Addr, and observes the
// reply as an answer from that address. Only a reply from p is observed: the
// node client refuses a response from any other node, and the heartbeat in it
// must be p's. A call that p has not answered within DownAfter is cancelled,
// and call returns an error wrapping errCallTimeout.
func (r *Runner) call(ctx context.Context, p PeerAddr, client pbconnect.PeerServiceClient) error {
	ctx, release := r.withCallDeadline(ctx, p)
	defer release()
	m, err := encodeHeartbeat(r.heartbeat())
	if err != nil {
		return fmt.Errorf("membership: this node's heartbeat: %w", err)
	}
	resp, err := client.Heartbeat(transport.WithPeer(ctx, p.ID), &pb.HeartbeatRequest{Heartbeat: m})
	if err != nil {
		if cause := context.Cause(ctx); errors.Is(cause, errCallTimeout) {
			return cause
		}
		return err
	}
	hb, unknown, err := decodeHeartbeat(resp.GetHeartbeat())
	if err != nil {
		return fmt.Errorf("%w from node %s: %w", errBadReply, p.ID, err)
	}
	if hb.From != p.ID {
		return fmt.Errorf("%w: node %s answered with a heartbeat from node %s", errBadReply, p.ID, hb.From)
	}
	r.heard(hb.ClusterLevel)
	r.table.observeReply(hb, p.Addr)
	r.noteUnknownValues(hb.From, unknown)
	return nil
}

// withCallDeadline returns a context that is cancelled once DownAfter has
// passed on the Runner's clock, with a cause wrapping errCallTimeout that
// names p. release cancels it, and returns once nothing watches the clock for
// it any longer.
func (r *Runner) withCallDeadline(ctx context.Context, p PeerAddr) (_ context.Context, release func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	expired := r.clock.After(DownAfter)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-expired:
			cancel(fmt.Errorf("%w: node %s at %s did not answer within %v", errCallTimeout, p.ID, p.Addr, DownAfter))
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		cancel(nil)
		<-watched
	}
}

// ServeHeartbeat is PeerService's Heartbeat: it observes the caller's
// heartbeat and replies with this node's own. The caller is the node that
// transport.RequireNode proved, never one the message names: a heartbeat from
// any other node is refused with PermissionDenied, and a malformed one with
// InvalidArgument, naming the field.
//
// It also learns where the caller can be called back: the call's remote IP
// with the port the heartbeat carries, as a hint to the table. Without it, a
// node that only ever calls out, as one that joined through another member
// does, is never called by anyone, so no peer can merge with it, and none
// can lead (spec section 12).
func (r *Runner) ServeHeartbeat(ctx context.Context, req *pb.HeartbeatRequest) (*pb.HeartbeatResponse, error) {
	caller, ok := transport.NodeFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeInternal, "membership: the heartbeat handler has no proven caller: PeerService must be served behind transport.RequireNode")
	}
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok || info.PeerAddr == "" {
		return nil, connect.NewError(connect.CodeInternal, "membership: the heartbeat handler has no remote address for the call")
	}
	host, _, err := net.SplitHostPort(info.PeerAddr)
	if err != nil {
		return nil, connect.Errorf(connect.CodeInternal, "membership: the call's remote address: %v", err)
	}
	hb, unknown, err := decodeHeartbeat(req.GetHeartbeat())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	if hb.From == caller {
		// Before answer observes the caller, so that its address is known
		// by the time it counts as connected: the replicator merges with
		// each connected store peer, and can call only one whose address it
		// knows. A heartbeat from another node, answer refuses.
		addr := net.JoinHostPort(host, strconv.FormatUint(uint64(hb.Port), 10))
		if err := r.table.Hint(PeerAddr{ID: caller, Addr: addr}); err != nil {
			return nil, connect.Errorf(connect.CodeInternal, "membership: %v", err)
		}
	}
	reply, err := r.answer(caller, hb, unknown)
	if err != nil {
		return nil, err
	}
	m, err := encodeHeartbeat(reply)
	if err != nil {
		return nil, connect.Errorf(connect.CodeInternal, "membership: this node's heartbeat: %v", err)
	}
	return &pb.HeartbeatResponse{Heartbeat: m}, nil
}

// answer observes hb, which node caller sent with the values unknown that
// this build does not know (decodeHeartbeat), and returns this node's
// heartbeat in reply.
func (r *Runner) answer(caller uuid.UUID, hb Heartbeat, unknown []unknownValue) (Heartbeat, error) {
	if hb.From == r.table.self {
		return Heartbeat{}, connect.Errorf(connect.CodeInvalidArgument, "membership: the heartbeat is from this node, %s, itself", hb.From)
	}
	if hb.From != caller {
		return Heartbeat{}, connect.Errorf(connect.CodePermissionDenied, "membership: node %s sent a heartbeat from node %s; a node sends only its own", caller, hb.From)
	}
	r.heard(hb.ClusterLevel)
	r.table.Observe(hb)
	r.noteUnknownValues(hb.From, unknown)
	return r.heartbeat(), nil
}

// noteUnknownValues logs unknown, the values that an observed heartbeat from
// peer carried and this build does not know, at Warn, once until they
// change, and at Info once a heartbeat from peer carries none.
func (r *Runner) noteUnknownValues(peer uuid.UUID, unknown []unknownValue) {
	if len(unknown) == 0 {
		r.unknownValues.Recovered(peer, "the peer reports only values this build knows again")
		return
	}
	reports := make([]string, len(unknown))
	for i, u := range unknown {
		reports[i] = string(u)
	}
	r.unknownValues.Failed(peer, "the peer reports values this build does not know, a newer build's: this node shows them as no report from it", errors.New(strings.Join(reports, ", ")))
}

// heartbeat returns this node's heartbeat now: its Status's Report, never its
// Priority. An invalid Status is a programming error, and heartbeat panics.
func (r *Runner) heartbeat() Heartbeat {
	s := r.status()
	if _, _, err := s.rank(r.table.self); err != nil {
		panic("membership: this node's own status is invalid: " + err.Error())
	}
	hb := Heartbeat{From: r.table.self, Report: s.Report, Wall: r.clock.Now(), Peers: r.table.KnownAddrs(), SkewedPeers: r.table.skewedPeers(), ClusterLevel: r.table.clusterLevel(), Port: r.port}
	if err := hb.check(); err != nil {
		panic("membership: this node's own heartbeat is invalid: " + err.Error())
	}
	return hb
}

// failureKinds name the ways a call can fail that a peer's log distinguishes,
// tried in order.
var failureKinds = []struct {
	err  error
	kind string
}{
	// The peer refused this node.
	{transport.ErrNotMember, "refused-not-member"},
	{transport.ErrKeyMismatch, "refused-key-mismatch"},
	{transport.ErrExpired, "refused-expired"},
	// This node refused the peer.
	{transport.ErrUnexpectedPeer, "unexpected-peer"},
	{ca.ErrRemoved, "peer-removed"},
	{ca.ErrNotMember, "peer-not-member"},
	{ca.ErrKeyMismatch, "peer-key-mismatch"},
	{ca.ErrExpired, "peer-expired"},
	{errBadReply, "bad-reply"},
	// The peer did not answer in time.
	{errCallTimeout, "timed-out"},
}

// failureKind names the way err failed a call. An error of no listed kind is
// named by its Connect code: unreachable peers fail as unavailable.
func failureKind(err error) string {
	for _, k := range failureKinds {
		if errors.Is(err, k.err) {
			return k.kind
		}
	}
	return "call-failed-" + connect.CodeOf(err).String()
}

// logTransition logs the outcome of a call to p if it changes how calls to p
// are going, and returns the kind of failure now under way, or "".
func (r *Runner) logTransition(p PeerAddr, failing string, err error) string {
	if err == nil {
		if failing != "" {
			r.log.Info("heartbeats to peer recovered", "peer", p.ID, "addr", p.Addr)
		}
		return ""
	}
	kind := failureKind(err)
	if kind != failing {
		r.log.Warn("heartbeat to peer failed", "peer", p.ID, "addr", p.Addr, "kind", kind, "err", err)
	}
	return kind
}
