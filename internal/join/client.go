package join

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/joincode"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/replication"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// retryInterval is how long Join waits before it calls again, after a call
// that failed in a way that calling again may mend.
const retryInterval = 2 * time.Second

// ErrRejected means the cluster rejected the joining node, or its join
// expired before the user decided.
var ErrRejected = errors.New("join: the cluster rejected this node, or its join expired")

// Config is what Join is run with. Every field is required.
type Config struct {
	// Dir is the node's data directory (nodefiles). It must hold no
	// identity, and no store.
	Dir string
	// Name is the node's display name.
	Name string
	// Hostname is the machine's hostname, one DNS label, which the node's
	// certificates name.
	Hostname string
	// Addr is the address of a member of the cluster, host:port, as
	// transport.ParseNodeAddr defines it. Every call of the join goes to it.
	Addr string
	// Facts are the machine's fixed facts, as nodeinfo.ReadFacts reads
	// them.
	Facts *pb.Facts
	// Dialer and Clock are the network and the time. The daemon passes the
	// real ones; tests pass an in-memory network and a fake clock.
	Dialer transport.Dialer
	Clock  clock.Clock
}

// check returns an error naming the first field of cfg that is unset or
// malformed, and returns Addr in canonical form.
func (cfg Config) check() (addr string, err error) {
	for _, f := range []struct {
		name  string
		unset bool
	}{
		{"Dir", cfg.Dir == ""},
		{"Name", cfg.Name == ""},
		{"Hostname", cfg.Hostname == ""},
		{"Addr", cfg.Addr == ""},
		{"Facts", cfg.Facts == nil},
		{"Dialer", cfg.Dialer == nil},
		{"Clock", cfg.Clock == nil},
	} {
		if f.unset {
			return "", fmt.Errorf("join: Config.%s is required", f.name)
		}
	}
	if err := ca.CheckLabel(cfg.Hostname); err != nil {
		return "", fmt.Errorf("join: Config.Hostname: %w", err)
	}
	return transport.ParseNodeAddr(cfg.Addr)
}

// Progress is where a join stands.
type Progress struct {
	// Code is the six-digit code, which the user compares with the code the
	// cluster shows, once the exchange has given it.
	Code string
	// State is the join's state: PENDING once the code is known, then
	// APPROVED or REJECTED. It is UNSPECIFIED before the code is known, and
	// in a join that ended in an error.
	State pb.JoinState
	// Err is a problem: one that Join works around, by calling again, in
	// every Progress but the last, or what ended the join in the last.
	Err error
}

// Join joins this machine to a cluster, through the member at cfg.Addr. It
// makes and saves the node's identity in cfg.Dir before it returns, runs the
// join exchange (spec §11), and reports each step on the channel it returns:
//   - PENDING with the code, once the leader holds the node's PENDING
//     record, and again whenever the wait goes on after a problem;
//   - a Progress with an error for each problem that Join works around, by
//     calling again: no member answers, the leader changes, or the leader
//     forgets the exchange, in which case Join begins it again, with a new
//     code;
//   - last, the outcome. APPROVED: Join has saved the node's certificates,
//     and for a leader-eligible node its store, which holds the cluster's
//     node records. REJECTED, with an error that satisfies
//     errors.Is(err, ErrRejected). Or the error that ended the join.
//
// The channel closes after the outcome. A join that ends other than
// APPROVED removes what it wrote to cfg.Dir, so the machine can try again.
// When ctx ends, the join ends; the channel closes, and may not carry the
// outcome.
//
// Join trusts the member it calls only for JoinStart, with
// transport.BootstrapClient; from then on it trusts only the cluster CA and
// web CA that JoinStart returned. The code tells the user whether the member
// it called was the cluster's.
func Join(ctx context.Context, cfg Config) (<-chan Progress, error) {
	addr, err := cfg.check()
	if err != nil {
		return nil, err
	}
	storePath := nodefiles.StorePath(cfg.Dir)
	switch _, err := os.Stat(storePath); {
	case err == nil:
		return nil, fmt.Errorf("join: %s exists, left from an earlier cluster; wipe the cluster state first", storePath)
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("join: check for a store left from an earlier cluster: %w", err)
	}
	id, err := nodefiles.NewIdentity(cfg.Name)
	if err != nil {
		return nil, err
	}
	keys, err := id.PublicKeys()
	if err != nil {
		return nil, err
	}
	if err := nodefiles.SaveIdentity(cfg.Dir, id); err != nil {
		return nil, err
	}
	j := &joiner{cfg: cfg, addr: addr, id: id, keys: keys, progress: make(chan Progress)}
	go j.run(ctx)
	return j.progress, nil
}

// joiner is one Join.
type joiner struct {
	cfg      Config
	addr     string // cfg.Addr in canonical form
	id       *nodefiles.Identity
	keys     nodefiles.PublicKeys
	progress chan Progress
}

// run runs the join until its outcome, reports it, and closes the progress
// channel.
func (j *joiner) run(ctx context.Context) {
	defer close(j.progress)
	outcome := j.join(ctx)
	if outcome.State != pb.JoinState_JOIN_STATE_APPROVED {
		if err := nodefiles.WipeCluster(j.cfg.Dir); err != nil {
			outcome.Err = errors.Join(outcome.Err, fmt.Errorf("join: remove what the join wrote: %w", err))
		}
	}
	j.report(ctx, outcome)
}

// report reports p, unless ctx ends first.
func (j *joiner) report(ctx context.Context, p Progress) {
	select {
	case j.progress <- p:
	case <-ctx.Done():
	}
}

// pause waits retryInterval, and reports false if ctx ends first.
func (j *joiner) pause(ctx context.Context) bool {
	select {
	case <-j.cfg.Clock.After(retryInterval):
		return true
	case <-ctx.Done():
		return false
	}
}

// join runs the exchange, beginning it again whenever the leader has
// forgotten it, then waits for the user's decision, and returns the outcome.
func (j *joiner) join(ctx context.Context) Progress {
	bootstrap := transport.BootstrapClient(j.cfg.Dialer)
	defer bootstrap.CloseIdleConnections()
	for {
		ex, err := j.exchange(ctx, bootstrap)
		if errors.Is(err, errBeginAgain) {
			j.report(ctx, Progress{Err: err})
			if !j.pause(ctx) {
				return Progress{Err: ctx.Err()}
			}
			continue
		}
		if err != nil {
			return Progress{Err: err}
		}
		defer ex.public.CloseIdleConnections()
		j.report(ctx, Progress{Code: ex.code, State: pb.JoinState_JOIN_STATE_PENDING})
		return j.await(ctx, ex)
	}
}

// errBeginAgain means the leader holds no exchange for the join, as when
// another node has begun to lead since JoinStart.
var errBeginAgain = errors.New("join: the leader holds no exchange for this join, as when another node has begun to lead: beginning it again, with a new code")

// trusted is what the join trusts once JoinStart has answered: the two CA
// certificates, and a JoinService client of the member that trusts the
// cluster CA alone.
type trusted struct {
	code            string
	caPEM, webCAPEM []byte
	webCA           *x509.Certificate
	public          *http.Client
	service         pbconnect.JoinServiceClient
}

// exchange runs JoinStart, with the bootstrap client, and JoinReveal, with a
// client that trusts the cluster CA that JoinStart returned. It returns
// errBeginAgain if the leader no longer holds the exchange at JoinReveal.
func (j *joiner) exchange(ctx context.Context, bootstrap *http.Client) (*trusted, error) {
	nonce, err := joincode.NewNonce()
	if err != nil {
		return nil, err
	}
	commit := joincode.Commit(nonce)
	start := pbconnect.NewJoinServiceClient(connect.NewClient(connecthttp.NewTransport(bootstrap, "https://"+j.addr)))
	var resp *pb.JoinStartResponse
	if err := j.retry(ctx, func() (err error) {
		resp, err = start.JoinStart(ctx, &pb.JoinStartRequest{
			JoinId:        j.id.ID.String(),
			CertPublicKey: j.keys.Cert,
			WrapPublicKey: j.keys.Wrap,
			WebPublicKey:  j.keys.Web,
			Name:          j.cfg.Name,
			Hostname:      j.cfg.Hostname,
			Facts:         j.cfg.Facts,
			Commit:        commit[:],
		})
		return err
	}); err != nil {
		return nil, fmt.Errorf("join: JoinStart: %w", err)
	}

	t, err := j.trust(resp, nonce)
	if err != nil {
		return nil, err
	}
	err = j.retry(ctx, func() error {
		_, err := t.service.JoinReveal(ctx, &pb.JoinRevealRequest{JoinId: j.id.ID.String(), NodeNonce: nonce[:]})
		return err
	})
	switch {
	case connect.CodeOf(err) == connect.CodeNotFound:
		t.public.CloseIdleConnections()
		return nil, fmt.Errorf("%w: %w", errBeginAgain, err)
	case err != nil:
		t.public.CloseIdleConnections()
		return nil, fmt.Errorf("join: JoinReveal: %w", err)
	}
	return t, nil
}

// trust parses what JoinStart returned: the cluster CA, which must be one
// (ca.ParseClusterCA), the web CA, and the leader's nonce. It returns the
// code of the exchange, and a client that trusts the cluster CA alone.
func (j *joiner) trust(resp *pb.JoinStartResponse, nonce joincode.Nonce) (*trusted, error) {
	if _, err := ca.ParseClusterCA(resp.GetCaCertPem()); err != nil {
		return nil, fmt.Errorf("join: JoinStart returned %w", err)
	}
	webCA, err := ca.ParseCACert(resp.GetWebCaCertPem())
	if err != nil {
		return nil, fmt.Errorf("join: JoinStart returned, as the web CA, %w", err)
	}
	var leaderNonce joincode.Nonce
	if len(resp.GetLeaderNonce()) != len(leaderNonce) {
		return nil, fmt.Errorf("join: JoinStart returned a leader nonce of %d bytes, want %d", len(resp.GetLeaderNonce()), len(leaderNonce))
	}
	copy(leaderNonce[:], resp.GetLeaderNonce())
	code, err := exchangeCode(j.keys.Cert, j.keys.Wrap, j.keys.Web, resp.GetCaCertPem(), resp.GetWebCaCertPem(), nonce, leaderNonce)
	if err != nil {
		return nil, fmt.Errorf("join: JoinStart returned %w", err)
	}
	public, err := transport.PublicClient(j.cfg.Dialer, resp.GetCaCertPem(), j.cfg.Clock.Now)
	if err != nil {
		return nil, err
	}
	return &trusted{
		code:     code,
		caPEM:    resp.GetCaCertPem(),
		webCAPEM: resp.GetWebCaCertPem(),
		webCA:    webCA,
		public:   public,
		service:  pbconnect.NewJoinServiceClient(connect.NewClient(connecthttp.NewTransport(public, "https://"+j.addr))),
	}, nil
}

// retry makes call, and makes it again after retryInterval for as long as
// it fails with Unavailable, reporting each failure. It returns call's last
// error, or ctx's.
func (j *joiner) retry(ctx context.Context, call func() error) error {
	for {
		err := call()
		if connect.CodeOf(err) != connect.CodeUnavailable {
			return err
		}
		j.report(ctx, Progress{Err: err})
		if !j.pause(ctx) {
			return ctx.Err()
		}
	}
}

// await waits for the user's decision with JoinAwait, through the member,
// calling it again after any failure, and returns the outcome.
func (j *joiner) await(ctx context.Context, t *trusted) Progress {
	waiting := true // whether the last Progress reported was PENDING, with no error
	for {
		outcome, err := j.awaitOnce(ctx, t, &waiting)
		if err == nil {
			return outcome
		}
		if ctx.Err() != nil {
			return Progress{Code: t.code, Err: ctx.Err()}
		}
		j.report(ctx, Progress{Code: t.code, State: pb.JoinState_JOIN_STATE_PENDING, Err: fmt.Errorf("join: waiting for the decision: %w", err)})
		waiting = false
		if !j.pause(ctx) {
			return Progress{Code: t.code, Err: ctx.Err()}
		}
	}
}

// awaitOnce calls JoinAwait once, and returns the outcome it delivers, or the
// error with which it ended before one. It reports PENDING when the wait
// goes on after a problem, as *waiting says.
func (j *joiner) awaitOnce(ctx context.Context, t *trusted, waiting *bool) (Progress, error) {
	stream, err := t.service.JoinAwait(ctx, &pb.JoinAwaitRequest{JoinId: j.id.ID.String()})
	if err != nil {
		return Progress{}, err
	}
	outcome, err := j.decision(ctx, t, stream, waiting)
	if closeErr := stream.Close(); closeErr != nil && err == nil {
		err = fmt.Errorf("close the stream: %w", closeErr)
	}
	return outcome, err
}

// decision receives stream's messages until the decision, and returns the
// outcome.
func (j *joiner) decision(ctx context.Context, t *trusted, stream pbconnect.JoinServiceJoinAwaitClientStream, waiting *bool) (Progress, error) {
	for {
		msg, err := stream.Receive()
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = errors.New("the stream ended before the decision")
			}
			return Progress{}, err
		}
		switch msg.GetState() {
		case pb.JoinState_JOIN_STATE_PENDING:
			if !*waiting {
				j.report(ctx, Progress{Code: t.code, State: pb.JoinState_JOIN_STATE_PENDING})
				*waiting = true
			}
		case pb.JoinState_JOIN_STATE_APPROVED:
			if err := j.approved(t, msg); err != nil {
				return Progress{Code: t.code, Err: err}, nil
			}
			return Progress{Code: t.code, State: pb.JoinState_JOIN_STATE_APPROVED}, nil
		case pb.JoinState_JOIN_STATE_REJECTED:
			return Progress{Code: t.code, State: pb.JoinState_JOIN_STATE_REJECTED, Err: fmt.Errorf("%w: %s", ErrRejected, msg.GetReason())}, nil
		default:
			return Progress{Code: t.code, Err: fmt.Errorf("join: JoinAwait sent the state %v", msg.GetState())}, nil
		}
	}
}

// approved checks APPROVED, and saves what it delivers: the node's
// certificates, and for a leader-eligible node its store, holding the
// cluster's node records. The node's own record must be APPROVED with its
// keys; its node certificate must pass the peer checks against the cluster
// CA and those records, and name this node; its web certificate must come
// from the web CA, for its web key.
func (j *joiner) approved(t *trusted, msg *pb.JoinAwaitResponse) error {
	members, nodes, err := checkMembers(msg.GetMembers())
	if err != nil {
		return err
	}
	own, ok := nodes[j.id.ID]
	switch {
	case !ok:
		return fmt.Errorf("join: APPROVED carries no node record of this node, %s", j.id.ID)
	case own.GetState() != pb.NodeState_NODE_STATE_APPROVED:
		return fmt.Errorf("join: APPROVED carries this node's record as %v", own.GetState())
	case !bytes.Equal(own.GetCertPublicKey(), j.keys.Cert) || !bytes.Equal(own.GetWrapPublicKey(), j.keys.Wrap) || !bytes.Equal(own.GetWebPublicKey(), j.keys.Web):
		return errors.New("join: APPROVED carries this node's record with keys other than this node's")
	}
	if err := j.checkNodeCert(t, msg.GetNodeCertPem(), nodes); err != nil {
		return err
	}
	if err := j.checkWebCert(t, msg.GetWebCertPem()); err != nil {
		return err
	}
	if err := nodefiles.SaveCerts(j.cfg.Dir, nodefiles.Certs{Node: msg.GetNodeCertPem(), Web: msg.GetWebCertPem(), CA: t.caPEM, WebCA: t.webCAPEM}); err != nil {
		return err
	}
	if own.GetPriority() == pb.Priority_PRIORITY_NEVER {
		return nil // a worker holds no store
	}
	return j.seed(members)
}

// checkMembers checks the members APPROVED carries: each must be a live node
// record that records.Check accepts (replication.FromProto). It returns
// them as store records, and decoded, by node.
func checkMembers(members []*pb.Record) ([]store.Record, map[uuid.UUID]*pb.NodeRecord, error) {
	recs := make([]store.Record, len(members))
	nodes := make(map[uuid.UUID]*pb.NodeRecord, len(members))
	for i, m := range members {
		r, err := replication.FromProto(m)
		if err != nil {
			return nil, nil, fmt.Errorf("join: APPROVED carries %w", err)
		}
		if r.Key.Kind != store.KindNode || r.Deleted {
			return nil, nil, fmt.Errorf("join: APPROVED carries %s/%s, which is not a live node record", r.Key.Kind, r.Key.ID)
		}
		n := &pb.NodeRecord{}
		if err := proto.Unmarshal(r.Value, n); err != nil {
			return nil, nil, fmt.Errorf("join: APPROVED carries node record %s: %w", r.Key.ID, err)
		}
		recs[i] = r
		// records.Check, in FromProto, checked that the key is a UUID in
		// canonical form.
		nodes[uuid.MustParse(r.Key.ID)] = n
	}
	return recs, nodes, nil
}

// checkNodeCert checks certPEM, the node certificate APPROVED delivers: it
// must pass every peer check against the cluster CA and nodes, the
// cluster's node records, and name this node.
func (j *joiner) checkNodeCert(t *trusted, certPEM []byte, nodes map[uuid.UUID]*pb.NodeRecord) error {
	cert, err := parseCertificate(certPEM)
	if err != nil {
		return fmt.Errorf("join: APPROVED carries, as the node certificate, %w", err)
	}
	verify, err := ca.VerifyPeer(t.caPEM, func(id uuid.UUID) ca.Membership {
		n, ok := nodes[id]
		switch {
		case !ok:
			return ca.NotMember()
		case n.GetState() == pb.NodeState_NODE_STATE_APPROVED:
			return ca.Approved(n.GetCertPublicKey())
		case n.GetState() == pb.NodeState_NODE_STATE_REMOVED:
			return ca.Removed()
		}
		return ca.NotMember()
	}, j.cfg.Clock.Now, false)
	if err != nil {
		return fmt.Errorf("join: %w", err)
	}
	if err := verify([][]byte{cert.Raw}); err != nil {
		return fmt.Errorf("join: the node certificate APPROVED carries: %w", err)
	}
	if id, err := ca.PeerID(cert); err != nil || id != j.id.ID {
		return fmt.Errorf("join: the node certificate APPROVED carries names node %s (%v), not this node, %s", id, err, j.id.ID)
	}
	return nil
}

// checkWebCert checks certPEM, the web certificate APPROVED delivers: it
// must be a server certificate from the web CA, valid now, for this node's
// web key.
func (j *joiner) checkWebCert(t *trusted, certPEM []byte) error {
	cert, err := parseCertificate(certPEM)
	if err != nil {
		return fmt.Errorf("join: APPROVED carries, as the web certificate, %w", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(t.webCA)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: j.cfg.Clock.Now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		return fmt.Errorf("join: the web certificate APPROVED carries: %w", err)
	}
	if !j.id.WebKey.PublicKey.Equal(cert.PublicKey) {
		return errors.New("join: the web certificate APPROVED carries is not for this node's web key")
	}
	return nil
}

// parseCertificate parses certPEM, which must hold one PEM certificate and
// nothing else but whitespace.
func parseCertificate(certPEM []byte) (*x509.Certificate, error) {
	block, rest := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("not one PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("a certificate that does not parse: %w", err)
	}
	return cert, nil
}

// seed creates the node's store, holding members, the cluster's node
// records with their stamps, so that the node can merge with its peers: its
// peers' checks of it, and its own of them, read its store
// (records.CheckReplicator).
func (j *joiner) seed(members []store.Record) error {
	s, err := store.Open(nodefiles.StorePath(j.cfg.Dir))
	if err != nil {
		return fmt.Errorf("join: create the store: %w", err)
	}
	err = s.ApplyBatch(hlc.New(j.id.ID, j.cfg.Clock, hlc.Stamp{}), members)
	if err != nil {
		err = fmt.Errorf("join: store the cluster's node records: %w", err)
	}
	if closeErr := s.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("join: close the store: %w", closeErr))
	}
	return err
}
