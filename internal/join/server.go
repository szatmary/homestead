// Package join is how a machine becomes a member and stays one. The join
// exchange (spec §11): a new machine asks to join a cluster, both sides show
// a six-digit code that the user compares, and the leader keeps the machine's
// node record PENDING until the user approves or rejects it; join.proto
// describes the calls. Then what the leader gives a member after its
// approval: renewed certificates (spec §9), and a worker's member list (spec
// §13); peer.proto describes those calls.
//
// The files split it:
//   - server.go: the leader's side, JoinService, and the decisions on a
//     pending join: Approve, Reject and ExpirePending;
//   - relay.go: how a member that does not lead passes JoinService's calls
//     on to the leader;
//   - client.go: the joining machine's side, Join;
//   - proof.go: the proof of its key that JoinAwait asks of the joining
//     node;
//   - certs.go: a node's checks of the certificates the leader issues it;
//   - renew.go: certificate renewal, RenewCert and Renew;
//   - members.go: a worker's member list, Members and FollowMembers;
//   - secretvalue.go: the values of a worker's containers' secrets, which
//     it asks for, SecretValue;
//   - leave.go: leaving, Leave;
//   - setupcode.go: a new setup code for a leader-eligible node that does
//     not lead, IssueSetupCode and SetupCode.
package join

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/joincode"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/rank"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/replication"
	"github.com/szatmary/homestead/internal/store"
)

// The leader's limits on joins (spec §11). Anyone on the network can start
// one, so the leader bounds what they can make it hold, in memory and in the
// store. records.Check bounds the size of the record a join writes.
const (
	// maxCallBytes is the most bytes of a JoinService request the leader
	// reads.
	maxCallBytes = 64 << 10
	// maxExchanges is the most exchanges the leader holds between JoinStart
	// and JoinReveal.
	maxExchanges = 16
	// exchangeTimeout is how long the leader holds an exchange that has not
	// been revealed.
	exchangeTimeout = 5 * time.Minute
	// maxPending is the most PENDING node records the cluster keeps.
	maxPending = 16
	// pendingTimeout is how long a join may wait for the user's decision
	// before it expires.
	pendingTimeout = time.Hour
	// maxAwaits is the most JoinAwait calls the leader keeps waiting at once
	// for one node. A newer call takes the place of the oldest (beginAwait),
	// so a node that calls again before the leader sees its last calls end,
	// as on a flaky link, is never refused. Calls wait only on PENDING
	// records, so maxPending bounds how many nodes there are to wait for.
	maxAwaits = 2
)

// Deps is what the Server needs of its node, a *daemon.Core, whose methods
// of the same names describe each. It is declared here because the daemon
// serves the Server. Store is called only on the leader, and for Members and
// SecretValue on a node that holds a store: a worker holds none. So is
// SecretValue, which reads a value from the KV, and whose error is a Connect
// error with the code and words the caller is to see.
// UpdateNode, the one way the Server writes a node record, refuses a node that does
// not lead, naming the leader (daemon.ErrNotLeader, daemon.ErrNoLeader),
// before it reads anything.
// RemoveNode refuses a node whose record is REMOVED already with an error
// that satisfies errors.Is(err, ErrRemovedAlready), and, unless force is
// set, one whose containers with Cluster folders didn't move off it first with a
// *NotMovedError. MoveClusterFoldersOff makes those moves alone, as RemoveNode
// does first, and fails as it does.
type Deps interface {
	IsLeader() bool
	LeaderAddr() (leader uuid.UUID, addr string, ok bool)
	LeaderClient() (client *http.Client, baseURL string, ok bool)
	Store() *store.Store
	SecretValue(ctx context.Context, name string) (value []byte, valueID string, err error)
	UpdateNode(id uuid.UUID, change func(current *pb.NodeRecord) (*pb.NodeRecord, error)) error
	RemoveNode(id uuid.UUID, force bool) error
	MoveClusterFoldersOff(ctx context.Context, id uuid.UUID) error
	IssueCerts(id uuid.UUID, hostname string) (nodefiles.Certs, error)
	IssueSetupCode(ctx context.Context) (string, error)
	Clock() clock.Clock
	CACertificates() (caPEM, webCAPEM []byte)
	ClusterFingerprint() string
}

// Server is a member's JoinService, and the decisions on a pending join. On
// the leader it answers the calls; on any other member it relays them to the
// leader (relay.go). JoinService is a public service: it must be served, with
// Mount, on the public mux, and never behind transport.RequireNode alone,
// since the joining node has no certificate.
type Server struct {
	d   Deps
	log *slog.Logger

	mu        sync.Mutex              // guards exchanges
	exchanges map[uuid.UUID]*exchange // by join_id

	awaitsMu sync.Mutex                 // guards awaits
	awaits   map[uuid.UUID][]*awaitCall // the JoinAwait calls waiting, by node, oldest first
}

// awaitCall is one JoinAwait call that waits on a PENDING record.
type awaitCall struct {
	replaced chan struct{} // closed when a newer call for the node takes its place
}

// exchange is one join between JoinStart and JoinReveal, as the leader holds
// it.
type exchange struct {
	record      *pb.NodeRecord // the PENDING record that the reveal writes, less its code and pending_since
	commit      [32]byte
	leaderNonce joincode.Nonce
	started     time.Time
}

// pendingRecord returns the PENDING record that the exchange's reveal
// writes, with code, and since as its pending_since.
func (ex *exchange) pendingRecord(code string, since time.Time) *pb.NodeRecord {
	rec := proto.Clone(ex.record).(*pb.NodeRecord)
	rec.JoinCode, rec.PendingSince = code, timestamppb.New(since)
	return rec
}

// The record that JoinStart checks holds stand-ins for the two parts of the
// record that the reveal writes not known before it, of the largest size
// each can encode to, so that the record written is no larger than the
// record checked:
//   - codeStandIn for the join code: every code is six digits long
//     (joincode.Code);
//   - sinceStandIn for pending_since, the time of the reveal: a negative
//     number of seconds encodes to ten bytes, the most a varint takes, and
//     999,999,999 nanoseconds to five, the most a valid timestamp's take.
const codeStandIn = "000000"

var sinceStandIn = time.Date(1, time.January, 1, 0, 0, 0, 999_999_999, time.UTC)

// NewServer returns the Server of the node d, which logs to log.
func NewServer(d Deps, log *slog.Logger) *Server {
	return &Server{d: d, log: log, exchanges: map[uuid.UUID]*exchange{}, awaits: map[uuid.UUID][]*awaitCall{}}
}

var _ pbconnect.JoinServiceHandler = (*Server)(nil)

// Mount serves s, as JoinService, on mux, reading at most maxCallBytes of
// each request.
func (s *Server) Mount(mux connecthttp.ServeMux) {
	rpc := connect.NewServer()
	pbconnect.RegisterJoinServiceHandler(rpc, s)
	connecthttp.Mount(mux, rpc, connecthttp.WithReadMaxBytes(maxCallBytes))
}

// JoinStart begins an exchange: see join.proto. A member that does not lead
// relays it to the leader.
func (s *Server) JoinStart(ctx context.Context, req *pb.JoinStartRequest) (*pb.JoinStartResponse, error) {
	if !s.d.IsLeader() {
		return relayStart(ctx, s.d, req)
	}
	id, err := parseJoinID(req.GetJoinId())
	if err != nil {
		return nil, err
	}
	ex, err := newExchange(id, req, s.d.Clock().Now(), s.log)
	if err != nil {
		return nil, err
	}
	// A first look, so that a join that cannot go on is refused before the
	// node shows a code; JoinReveal looks again as it writes.
	if err := s.checkNewJoin(id, ex.record); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgetOldExchanges(ex.started)
	if _, ok := s.exchanges[id]; !ok && len(s.exchanges) >= maxExchanges {
		return nil, connect.NewError(connect.CodeResourceExhausted, fmt.Sprintf(
			"join: %d join exchanges are under way, the most the leader holds at once: begin again once one ends, within %v", maxExchanges, exchangeTimeout))
	}
	s.exchanges[id] = ex
	caPEM, webCAPEM := s.d.CACertificates()
	return &pb.JoinStartResponse{CaCertPem: caPEM, WebCaCertPem: webCAPEM, LeaderNonce: ex.leaderNonce[:]}, nil
}

// newExchange returns the exchange that req begins at now, for the node id.
// Before anything is kept of req, it drops from req's facts what this build
// does not know (knownFacts), logging that to log, and checks the PENDING
// record that the exchange's reveal writes, its code and pending_since
// aside, with records.Check: the keys, the hostname, the name, and the
// record's size.
func newExchange(id uuid.UUID, req *pb.JoinStartRequest, now time.Time, log *slog.Logger) (*exchange, error) {
	ex := &exchange{started: now}
	if len(req.GetCommit()) != len(ex.commit) {
		return nil, invalid("commit is %d bytes, want %d", len(req.GetCommit()), len(ex.commit))
	}
	copy(ex.commit[:], req.GetCommit())
	if req.GetFacts() == nil {
		return nil, invalid("no facts: the leader needs them, to choose the node's default priority among them")
	}
	facts := knownFacts(id, req.GetFacts(), log)
	ex.record = &pb.NodeRecord{
		Id:            id.String(),
		Name:          req.GetName(),
		Hostname:      req.GetHostname(),
		CertPublicKey: req.GetCertPublicKey(),
		WrapPublicKey: req.GetWrapPublicKey(),
		WebPublicKey:  req.GetWebPublicKey(),
		State:         pb.NodeState_NODE_STATE_PENDING,
		Priority:      rank.DefaultPriority(facts.GetBattery(), facts.GetDiskEncryption(), req.GetPodman().GetOk()),
		Facts:         facts,
		PendingPodman: req.GetPodman(),
		DataLevel:     req.GetDataLevel(),
	}
	candidate, err := proto.Marshal(ex.pendingRecord(codeStandIn, sinceStandIn))
	if err != nil {
		return nil, invalid("encode the node record: %v", err)
	}
	if err := records.Check(store.Record{Key: nodeKey(id), Value: candidate}); err != nil {
		return nil, invalid("%v", err)
	}
	ex.leaderNonce = joincode.NewNonce()
	return ex, nil
}

// knownFacts returns facts, which the joining node id sent, less a disk
// encryption this build does not know: one added since, which a newer node
// reports. It drops the value and its reason, as a heartbeat's is dropped
// (membership), so the pending node's disk shows as not reported, as from a
// build before the field, and its Store CA starts off (rank.DefaultPriority).
// It logs the drop at Warn, naming id.
func knownFacts(id uuid.UUID, facts *pb.Facts, log *slog.Logger) *pb.Facts {
	disk := facts.GetDiskEncryption()
	if _, known := pb.DiskEncryption_name[int32(disk)]; known {
		return facts
	}
	log.Warn("a join's facts name a disk encryption this build does not know, a newer build's: the value is dropped", "join_id", id, "disk_encryption", int32(disk))
	kept := proto.Clone(facts).(*pb.Facts)
	kept.DiskEncryption, kept.DiskEncryptionReason = pb.DiskEncryption_DISK_ENCRYPTION_UNSPECIFIED, ""
	return kept
}

// JoinReveal ends an exchange, and writes the joining node's PENDING record:
// see join.proto. A member that does not lead relays it to the leader.
func (s *Server) JoinReveal(ctx context.Context, req *pb.JoinRevealRequest) (*pb.JoinRevealResponse, error) {
	if !s.d.IsLeader() {
		return relayReveal(ctx, s.d, req)
	}
	id, err := parseJoinID(req.GetJoinId())
	if err != nil {
		return nil, err
	}
	var nonce joincode.Nonce
	if len(req.GetNodeNonce()) != len(nonce) {
		return nil, invalid("node_nonce is %d bytes, want %d", len(req.GetNodeNonce()), len(nonce))
	}
	copy(nonce[:], req.GetNodeNonce())
	now := s.d.Clock().Now()
	ex, err := s.takeExchange(id, nonce, now)
	if err != nil {
		return nil, err
	}
	_, webCAPEM := s.d.CACertificates()
	webCAFingerprint, err := ca.Fingerprint(webCAPEM)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "join: JoinReveal: the web CA certificate: "+err.Error()).WithCause(err)
	}
	code := joincode.Code(ex.record.GetCertPublicKey(), ex.record.GetWrapPublicKey(), ex.record.GetWebPublicKey(),
		s.d.ClusterFingerprint(), webCAFingerprint, nonce, ex.leaderNonce)
	err = s.d.UpdateNode(id, func(*pb.NodeRecord) (*pb.NodeRecord, error) {
		if err := s.checkNewJoin(id, ex.record); err != nil {
			return nil, err
		}
		// A join waits pendingTimeout from now, when its record is written.
		return ex.pendingRecord(code, now), nil
	})
	if err != nil {
		return nil, s.updateError("JoinReveal", err)
	}
	return &pb.JoinRevealResponse{}, nil
}

// takeExchange ends the exchange of node id, at now, and returns it if nonce
// is the nonce that its JoinStart's commit was made from.
func (s *Server) takeExchange(id uuid.UUID, nonce joincode.Nonce, now time.Time) (*exchange, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgetOldExchanges(now)
	ex, ok := s.exchanges[id]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf(
			"join: the leader holds no join exchange for %s: none began on it, or it began %v or more ago; begin again with JoinStart", id, exchangeTimeout))
	}
	delete(s.exchanges, id) // a reveal ends the exchange, whatever comes of it
	if !joincode.VerifyReveal(ex.commit, nonce) {
		return nil, connect.NewError(connect.CodePermissionDenied, fmt.Sprintf(
			"join: the nonce revealed for %s is not the one its JoinStart's commit was made from: the exchange is ended", id))
	}
	return ex, nil
}

// ErrRemovedKey means a join presented a public key of a removed node: the
// cluster refuses that machine's keys for good, and a join with any of them
// never becomes pending (spec §5.5).
var ErrRemovedKey = errors.New("this machine's key belongs to a removed node")

// checkNewJoin returns nil if a join of node id, whose PENDING record would be
// joining, less its code and pending_since, may go on: the store holds no
// record of id, live or deleted; no REMOVED record holds any of joining's
// three public keys, each as the same kind of key; joining's build is not
// below the cluster's data level; and the store holds fewer than maxPending
// PENDING records. A join never replaces a node record, nor takes the ID of a
// node that was removed or rejected, nor the key of one that was removed: that
// is refused, AlreadyExists, with ErrRemovedKey as its message and its cause.
// A build below the cluster's data level could take none of its records:
// FailedPrecondition, with records.ErrOlderRelease as its message. JoinReveal
// checks it within UpdateNode, so no other write comes between the check and
// the write of the PENDING record.
func (s *Server) checkNewJoin(id uuid.UUID, joining *pb.NodeRecord) error {
	_, held, err := s.d.Store().Lookup(nodeKey(id))
	if err != nil {
		return storeError(err)
	}
	if held {
		return connect.NewError(connect.CodeAlreadyExists, fmt.Sprintf(
			"join: the cluster holds, or held, a node record for %s, which a join never replaces: join with a new identity", id))
	}
	nodes, err := records.Nodes(s.d.Store())
	if err != nil {
		return storeError(err)
	}
	pending := 0
	for _, n := range nodes {
		switch n.GetState() {
		case pb.NodeState_NODE_STATE_PENDING:
			pending++
		case pb.NodeState_NODE_STATE_REMOVED:
			if sharesKey(n, joining) {
				return connect.NewError(connect.CodeAlreadyExists, ErrRemovedKey.Error()).WithCause(ErrRemovedKey)
			}
		}
	}
	level, err := records.ClusterLevel(s.d.Store())
	if err != nil {
		return storeError(err)
	}
	if joining.GetDataLevel() < level {
		return connect.NewError(connect.CodeFailedPrecondition, records.ErrOlderRelease.Error()).WithCause(records.ErrOlderRelease)
	}
	if pending >= maxPending {
		return connect.NewError(connect.CodeResourceExhausted, fmt.Sprintf(
			"join: %d pending joins wait for approval, the most the cluster keeps: approve or reject one first", maxPending))
	}
	return nil
}

// sharesKey reports whether removed, a REMOVED node record, holds a public key
// of joining's, as the same kind of key: its certificate, wrapping or web key.
// joining passed records.Check as PENDING, so it holds all three, none empty.
func sharesKey(removed, joining *pb.NodeRecord) bool {
	return bytes.Equal(removed.GetCertPublicKey(), joining.GetCertPublicKey()) ||
		bytes.Equal(removed.GetWrapPublicKey(), joining.GetWrapPublicKey()) ||
		bytes.Equal(removed.GetWebPublicKey(), joining.GetWebPublicKey())
}

// forgetOldExchanges forgets every exchange that began exchangeTimeout or
// more before now. s.mu must be held.
func (s *Server) forgetOldExchanges(now time.Time) {
	for id, ex := range s.exchanges {
		if !now.Before(ex.started.Add(exchangeTimeout)) {
			delete(s.exchanges, id)
		}
	}
}

// JoinAwait streams the state of a join: see join.proto. A member that does
// not lead relays it to the leader.
//
// On the leader it looks at the joining node's record when the call begins,
// at every store change, and every membership.Interval, when it also looks
// whether this node still leads: nothing else tells it. The first look at a
// live record checks the caller's proof of the record's key (awaitProof).
// A call waits on a PENDING record only once its proof is checked, and at
// most maxAwaits wait for a node at once (beginAwait). It delivers APPROVED
// with the certificates it issues then (Deps.IssueCerts), so a leader change
// between approval and delivery needs nothing carried over.
func (s *Server) JoinAwait(ctx context.Context, req *pb.JoinAwaitRequest, stream pbconnect.JoinServiceJoinAwaitServerStream) error {
	if !s.d.IsLeader() {
		return relayAwait(ctx, s.d, req, stream)
	}
	id, err := parseJoinID(req.GetJoinId())
	if err != nil {
		return err
	}
	proof := &awaitProof{signature: req.GetSignature()}
	// Subscribe before the first look, so no change is missed.
	stored, unsubscribe := s.d.Store().Subscribe()
	defer unsubscribe()
	look := s.d.Clock().NewTicker(membership.Interval)
	defer look.Stop()
	var waiting *awaitCall // once the call waits on the PENDING record
	defer func() {
		if waiting != nil {
			s.endAwait(id, waiting)
		}
	}()
	for {
		if !s.d.IsLeader() {
			return connect.NewError(connect.CodeUnavailable, "join: the node answering JoinAwait no longer leads: call it again")
		}
		state, err := s.joinState(id, proof)
		if err != nil {
			return err
		}
		if state.GetState() != pb.JoinState_JOIN_STATE_PENDING {
			return stream.Send(state)
		}
		if waiting == nil {
			waiting = s.beginAwait(id)
			if err := stream.Send(state); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			// The daemon ends every call's context as it stops. Canceled
			// would end the joining node's join (mendable); the join goes on
			// once a leader answers again.
			return connect.NewError(connect.CodeUnavailable, "join: this node is stopping: call again")
		case <-waiting.replaced:
			return connect.NewError(connect.CodeUnavailable, fmt.Sprintf(
				"join: a newer JoinAwait call for node %s took the place of this one, as the leader keeps at most %d waiting for a node: call again", id, maxAwaits))
		case _, ok := <-stored:
			if !ok {
				return connect.NewError(connect.CodeUnavailable, "join: the leader's store closed")
			}
		case <-look.C():
		}
	}
}

// beginAwait returns a new call waiting for node id. When maxAwaits wait for
// it already, the new call takes the place of the oldest: its replaced
// channel closes, and it ends with Unavailable, after which the joining node
// calls again. A call begins to wait only once its proof is checked, so only
// the holder of the node's key can take the place of one.
func (s *Server) beginAwait(id uuid.UUID) *awaitCall {
	s.awaitsMu.Lock()
	defer s.awaitsMu.Unlock()
	calls := s.awaits[id]
	if len(calls) >= maxAwaits {
		close(calls[0].replaced)
		calls = calls[1:]
	}
	call := &awaitCall{replaced: make(chan struct{})}
	s.awaits[id] = append(calls, call)
	return call
}

// endAwait forgets call, a call that waited for node id, unless a newer
// call has taken its place already.
func (s *Server) endAwait(id uuid.UUID, call *awaitCall) {
	s.awaitsMu.Lock()
	defer s.awaitsMu.Unlock()
	calls := slices.DeleteFunc(s.awaits[id], func(c *awaitCall) bool { return c == call })
	if len(calls) == 0 {
		delete(s.awaits, id)
		return
	}
	s.awaits[id] = calls
}

// joinState returns the state of node id's join, as JoinAwait sends it: for
// an APPROVED node, with its certificates and the cluster's node records. It
// reads the node's record once. A deletion marker is REJECTED: the join was
// rejected or expired. No record at all is NotFound: the PENDING record may
// not have reached this leader yet. A live record must pass records.Check,
// and proof must prove its key, or nothing is returned but the error.
func (s *Server) joinState(id uuid.UUID, proof *awaitProof) (*pb.JoinAwaitResponse, error) {
	r, ok, err := s.d.Store().Lookup(nodeKey(id))
	switch {
	case err != nil:
		return nil, storeError(err)
	case !ok:
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf(
			"join: the leader's store holds no record of node %s: its join has not begun, or has not reached this leader yet", id))
	case r.Deleted:
		return &pb.JoinAwaitResponse{
			State:  pb.JoinState_JOIN_STATE_REJECTED,
			Reason: fmt.Sprintf("the join of node %s was rejected, or expired after %v pending", id, pendingTimeout),
		}, nil
	}
	rec, err := records.CheckedNode(r)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, "join: "+err.Error()).WithCause(err)
	}
	if err := proof.check(id, rec, s.d.ClusterFingerprint()); err != nil {
		return nil, err
	}
	switch rec.GetState() {
	case pb.NodeState_NODE_STATE_PENDING:
		return &pb.JoinAwaitResponse{State: pb.JoinState_JOIN_STATE_PENDING}, nil
	case pb.NodeState_NODE_STATE_APPROVED:
		return s.approval(id, rec)
	case pb.NodeState_NODE_STATE_REMOVED:
		return &pb.JoinAwaitResponse{
			State:  pb.JoinState_JOIN_STATE_REJECTED,
			Reason: fmt.Sprintf("node %s was removed from the cluster", id),
		}, nil
	}
	return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf(
		"join: the record of node %s is in state %v, which JoinAwait has no answer for", id, rec.GetState()))
}

// approval returns APPROVED for node id, whose record is rec: the
// certificates the leader issues it now, and every node record of the store.
func (s *Server) approval(id uuid.UUID, rec *pb.NodeRecord) (*pb.JoinAwaitResponse, error) {
	certs, err := s.d.IssueCerts(id, rec.GetHostname())
	if err != nil {
		return nil, s.leaderError("JoinAwait", err)
	}
	nodes, err := s.d.Store().List(store.KindNode)
	if err != nil {
		return nil, storeError(err)
	}
	members := make([]*pb.Record, len(nodes))
	for i, r := range nodes {
		members[i] = replication.ToProto(r)
	}
	return &pb.JoinAwaitResponse{
		State:       pb.JoinState_JOIN_STATE_APPROVED,
		NodeCertPem: certs.Node,
		WebCertPem:  certs.Web,
		Members:     members,
	}, nil
}

// Approve makes the pending join of node id an approved member, with priority
// p, which may be any valid priority, NEVER included; any other is
// ErrInvalidPriority. A priority other than NEVER makes the node
// leader-eligible, which needs the Podman check of its join to have passed
// (ErrNeedsPodman). A node whose build is below the cluster's data level is a
// *records.LevelError, naming it. Approve writes no key wrap and issues no
// certificate: the leader's housekeeping wraps the data key for a
// leader-eligible node, and JoinAwait issues the certificates as it delivers
// the approval. Only the leader approves: Deps.UpdateNode refuses any other
// node, naming the leader, before it reads anything.
func (s *Server) Approve(id uuid.UUID, p pb.Priority) error {
	if _, _, err := rank.PriorityValue(p); err != nil {
		return fmt.Errorf("%w: approve node %s: %w", ErrInvalidPriority, id, err)
	}
	err := s.d.UpdateNode(id, func(rec *pb.NodeRecord) (*pb.NodeRecord, error) {
		if err := checkPending(rec); err != nil {
			return nil, err
		}
		// The Podman check is the joining node's own report, which the
		// leader takes as it is: the gate keeps a user from approving a
		// machine that can't run the services as leader-eligible, for
		// usability, not for security. A node that reports a Podman it
		// doesn't have fails its Services row once it is admitted.
		if p != pb.Priority_PRIORITY_NEVER {
			podman := rec.GetPendingPodman()
			reported := doctor.Check{Name: doctor.PodmanCheck, OK: podman.GetOk(), Found: podman.GetFound(), Fix: podman.GetFix()}
			if err := CheckPodman(reported, podman != nil); err != nil {
				return nil, err
			}
		}
		// The level may have risen while the join waited.
		level, err := records.ClusterLevel(s.d.Store())
		if err != nil {
			return nil, err
		}
		if rec.GetDataLevel() < level {
			return nil, &records.LevelError{Need: level, Behind: []string{rec.GetName()}}
		}
		rec.State, rec.Priority = pb.NodeState_NODE_STATE_APPROVED, p
		rec.JoinCode, rec.PendingSince, rec.PendingPodman = "", nil, nil
		return rec, nil
	})
	if err != nil {
		return fmt.Errorf("join: approve node %s: %w", id, err)
	}
	return nil
}

// Reject ends the pending join of node id: it deletes the node's PENDING
// record, and JoinAwait tells the waiting node REJECTED. Only the leader
// rejects, as only it approves.
func (s *Server) Reject(id uuid.UUID) error {
	err := s.d.UpdateNode(id, func(rec *pb.NodeRecord) (*pb.NodeRecord, error) {
		return nil, checkPending(rec) // no record in its place: it is deleted
	})
	if err != nil {
		return fmt.Errorf("join: reject node %s: %w", id, err)
	}
	return nil
}

// ExpirePending deletes each PENDING record written pendingTimeout or more
// before now (pending_since), as Reject does. Only the leader's housekeeping
// calls it, which runs only while its node leads; Deps.UpdateNode refuses a
// node that stops leading meanwhile. It tries every one, and returns the
// errors of those it could not delete.
func (s *Server) ExpirePending(now time.Time) error {
	nodes, err := records.Nodes(s.d.Store())
	if err != nil {
		return fmt.Errorf("join: expire pending joins: %w", err)
	}
	var errs []error
	for _, n := range nodes {
		if !expired(n, now) {
			continue
		}
		// records.Nodes checked that the id is a UUID in canonical form.
		err := s.d.UpdateNode(uuid.MustParse(n.GetId()), func(rec *pb.NodeRecord) (*pb.NodeRecord, error) {
			if !expired(rec, now) {
				return rec, nil // decided on since the look: left as it is
			}
			return nil, nil
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("join: expire the pending join of node %s: %w", n.GetId(), err))
		}
	}
	return errors.Join(errs...)
}

// expired reports whether rec, a node record or nil for none, is PENDING,
// and was written pendingTimeout or more before now (pending_since).
func expired(rec *pb.NodeRecord, now time.Time) bool {
	return rec.GetState() == pb.NodeState_NODE_STATE_PENDING && !now.Before(rec.GetPendingSince().AsTime().Add(pendingTimeout))
}

// ErrNotPending means Approve or Reject named a node that is not a pending
// join: the store holds no PENDING record of it.
var ErrNotPending = errors.New("join: not a pending join: the store holds no PENDING record of the node")

// ErrNeedsPodman means a change would make a node leader-eligible whose
// Podman doesn't work, as its latest Doctor check of it says: a
// leader-eligible node runs the services container, with Podman. Approve
// refuses it, and so does the daemon's change of a worker's priority, and
// its Init.
var ErrNeedsPodman = errors.New("needs Podman")

// CheckPodman returns nil if c, a node's Doctor check of Podman, passed;
// otherwise an error that satisfies errors.Is(err, ErrNeedsPodman), saying
// what the check found, and its fix. ok is false for a node whose Doctor has
// no Podman check, as doctor.Podman returns it.
func CheckPodman(c doctor.Check, ok bool) error {
	switch {
	case !ok:
		return fmt.Errorf("%w: the node reports no Podman check", ErrNeedsPodman)
	case !c.OK:
		return fmt.Errorf("%w: Podman %s; fix: %s", ErrNeedsPodman, c.Found, c.Fix)
	}
	return nil
}

// ErrInvalidPriority means Approve was given a priority that no node may
// have (rank.PriorityValue): UNSPECIFIED, or one that is unknown.
var ErrInvalidPriority = errors.New("join: not a priority a node may have")

// checkPending returns nil if rec, a node record or nil for none, is
// PENDING, and an error wrapping ErrNotPending, which says what the store
// holds of the node instead, otherwise.
func checkPending(rec *pb.NodeRecord) error {
	switch {
	case rec == nil:
		return fmt.Errorf("%w: it holds no record of it", ErrNotPending)
	case rec.GetState() != pb.NodeState_NODE_STATE_PENDING:
		return fmt.Errorf("%w: the node is %v", ErrNotPending, rec.GetState())
	}
	return nil
}

// updateError returns err, from Deps.UpdateNode during call, as the call's
// error: a refusal that the change made, a *connect.Error, as it is, and any
// other as leaderError says.
func (s *Server) updateError(call string, err error) *connect.Error {
	if refusal, ok := errors.AsType[*connect.Error](err); ok {
		return refusal
	}
	return s.leaderError(call, err)
}

// leaderError returns err, from the node's write path or IssueCerts during
// call, as the call's error: Unavailable once this node no longer leads,
// which a caller mends by calling again, and Internal otherwise.
func (s *Server) leaderError(call string, err error) *connect.Error {
	if !s.d.IsLeader() {
		return connect.NewError(connect.CodeUnavailable, "join: "+call+": this node stopped leading: call again: "+err.Error()).WithCause(err)
	}
	return connect.NewError(connect.CodeInternal, "join: "+call+": "+err.Error()).WithCause(err)
}

// storeError returns err, from the node's store, as a call's error:
// Unavailable once the store has closed, as it does when the node stops,
// and Internal otherwise.
func storeError(err error) *connect.Error {
	if errors.Is(err, store.ErrClosed) {
		return connect.NewError(connect.CodeUnavailable, "join: "+err.Error()).WithCause(err)
	}
	return connect.NewError(connect.CodeInternal, "join: "+err.Error()).WithCause(err)
}

// invalid returns InvalidArgument, saying what format and args say.
func invalid(format string, args ...any) *connect.Error {
	return connect.NewError(connect.CodeInvalidArgument, "join: "+fmt.Sprintf(format, args...))
}

// parseJoinID parses a join_id: a node's id (ca.ParseNodeID).
func parseJoinID(s string) (uuid.UUID, error) {
	id, err := ca.ParseNodeID(s)
	if err != nil {
		return uuid.Nil, invalid("join_id: %v", err)
	}
	return id, nil
}

// nodeKey is the store key of node id's record.
func nodeKey(id uuid.UUID) store.Key { return store.Key{Kind: store.KindNode, ID: id.String()} }
