package join

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/joincode"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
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

// Config is what Join is run with. Every field is required, but Podman.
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
	// Podman is the node's Doctor check of Podman, as PodmanOf gives it,
	// which its PENDING record keeps: only a node whose Podman works may be
	// approved leader-eligible. nil when its Doctor has none.
	Podman *pb.PodmanCheck
	// DataLevel is the highest data level the node's build understands
	// (records.DataLevel).
	DataLevel uint32
	// Dialer and Clock are the network and the time. The daemon passes the
	// real ones; tests pass an in-memory network and a fake clock.
	Dialer transport.Dialer
	Clock  clock.Clock
	// Log receives what Join logs.
	Log *slog.Logger
}

// PodmanOf returns the Podman check that a node whose Doctor found checks
// sends with its join (Config.Podman): nil if they hold none.
func PodmanOf(checks []doctor.Check) *pb.PodmanCheck {
	c, ok := doctor.Podman(checks)
	if !ok {
		return nil
	}
	return &pb.PodmanCheck{Ok: c.OK, Found: c.Found, Fix: c.Fix}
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
		{"Log", cfg.Log == nil},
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
	// cluster shows, once the leader has confirmed that it holds the node's
	// PENDING record, with the code.
	Code string
	// State is the join's state: PENDING once the code is known, then
	// APPROVED or REJECTED. It is UNSPECIFIED before the code is known, and
	// in a join that ended in an error.
	State pb.JoinState
	// Reason is why the cluster rejected the node, as the leader said it,
	// which tells a user's rejection from an expired join: REJECTED only.
	Reason string
	// Via is the member that sent APPROVED, the one at Config.Addr, as the
	// peer checks name it: APPROVED only. A node that joined by address knows
	// no other member's address as it starts, and reaches the cluster
	// through this one.
	Via uuid.UUID
	// Err is a problem: one that Join works around, by calling again, in
	// every Progress but the last, or what ended the join in the last.
	Err error
	// Outcome marks the last Progress, the join's outcome, whose Err, if
	// any, ended the join: an Err in any other is a problem that Join works
	// around.
	Outcome bool
}

// Join joins this machine to a cluster, through the member at cfg.Addr. It
// makes and saves the node's identity in cfg.Dir before it returns, runs the
// join exchange (spec §11), and reports each step on the channel it returns:
//   - PENDING with the code, once the leader confirms that it holds the
//     node's PENDING record, and again whenever the wait goes on after a
//     problem;
//   - a Progress with an error for each problem that Join works around, by
//     calling again: a call that fails in a way calling again may mend
//     (mendable), as when no member answers, the leader changes, or an
//     answer is lost; or a leader that holds no record of the join, in which
//     case Join begins the exchange again, with a new code;
//   - last, the outcome, which alone is marked Outcome. APPROVED, naming the
//     member it joined through (Via): Join has saved the node's
//     certificates, the cluster's node records: for a leader-eligible node
//     as its store, and for a worker as its member list (members.json); the
//     address of the member it joined through, in peers.json; and the node's
//     priority, in node.json. REJECTED, with the leader's reason, and an
//     error that satisfies errors.Is(err, ErrRejected). Or the error that
//     ended the join.
//
// Any other failed call ends the join. The channel closes after the
// outcome. A join that ends other than APPROVED removes what it wrote to
// cfg.Dir, so the machine can try again. When ctx ends, the join ends; the
// channel closes, and may not carry the outcome.
//
// Join trusts the member it calls only for JoinStart, with
// transport.BootstrapClient; from then on it trusts only the cluster CA and
// web CA that JoinStart returned. The code tells the user whether the member
// it called was the cluster's. It proves to JoinAwait that it holds the
// node's certificate key (proof.go).
//
// A JoinReveal that ends without an answer, or is answered NotFound, need not
// end the exchange: the leader may hold the PENDING record, and the answer
// may be what was lost. Join asks JoinAwait, and goes on with the exchange's
// code if the leader holds the record; it begins the exchange again only
// when JoinAwait finds none.
func Join(ctx context.Context, cfg Config) (<-chan Progress, error) {
	addr, err := cfg.check()
	if err != nil {
		return nil, err
	}
	storePath := nodefiles.StorePath(cfg.Dir)
	switch _, err := os.Stat(storePath); {
	case err == nil:
		return nil, fmt.Errorf("join: %s exists, left from an earlier cluster; %s", storePath, nodefiles.StartAfresh(cfg.Dir))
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
	outcome.Outcome = true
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

// join runs the exchange until the leader holds the node's PENDING record,
// beginning it again whenever the leader holds no record of it, then waits
// for the user's decision, and returns the outcome.
func (j *joiner) join(ctx context.Context) Progress {
	bootstrap := transport.BootstrapClient(j.cfg.Dialer)
	defer bootstrap.CloseIdleConnections()
	// sent is the exchange this node revealed last: the leader may hold its
	// PENDING record, though no answer said so.
	var sent *trusted
	defer func() {
		if sent != nil {
			sent.public.CloseIdleConnections()
		}
	}()
	for {
		t, confirmed, err := j.exchange(ctx, bootstrap, sent)
		if err != nil {
			return Progress{Err: err}
		}
		if sent != nil && sent != t {
			sent.public.CloseIdleConnections()
		}
		sent = t
		outcome, again := j.await(ctx, t, confirmed)
		if again == nil {
			return outcome
		}
		j.report(ctx, Progress{Err: again})
		if !j.pause(ctx) {
			return Progress{Err: ctx.Err()}
		}
	}
}

// errBeginAgain means the leader holds no record of the node's join, though
// the node has revealed an exchange: Join begins the exchange again.
var errBeginAgain = errors.New("join: the leader holds no record of this node's join: beginning the exchange again, with a new code")

// trusted is what the join trusts once JoinStart has answered: the two CA
// certificates, and a JoinService client of the member that trusts the
// cluster CA alone. It holds the exchange's code, and the proof of the
// node's key that JoinAwait asks for, made for that cluster CA.
type trusted struct {
	code            string
	proof           []byte
	caPEM, webCAPEM []byte
	webCA           *x509.Certificate
	public          *http.Client
	service         pbconnect.JoinServiceClient
}

// exchange runs JoinStart, with the bootstrap client, and JoinReveal, with a
// client that trusts the cluster CA that JoinStart returned. It returns the
// exchange, and whether the leader confirmed that it holds the node's
// PENDING record: it did not when JoinReveal ended without an answer, or
// was answered NotFound, as when another node has begun to lead. A JoinStart
// refused because the leader holds a record of this node, which only an
// exchange revealed before, sent, can have written, returns sent,
// unconfirmed.
func (j *joiner) exchange(ctx context.Context, bootstrap *http.Client, sent *trusted) (*trusted, bool, error) {
	nonce := joincode.NewNonce()
	commit := joincode.Commit(nonce)
	start := pbconnect.NewJoinServiceClient(connect.NewClient(connecthttp.NewTransport(bootstrap, "https://"+j.addr)))
	var resp *pb.JoinStartResponse
	err := j.retry(ctx, func() (err error) {
		resp, err = start.JoinStart(ctx, &pb.JoinStartRequest{
			JoinId:        j.id.ID.String(),
			CertPublicKey: j.keys.Cert,
			WrapPublicKey: j.keys.Wrap,
			WebPublicKey:  j.keys.Web,
			Name:          j.cfg.Name,
			Hostname:      j.cfg.Hostname,
			Facts:         j.cfg.Facts,
			Podman:        j.cfg.Podman,
			Commit:        commit[:],
			DataLevel:     j.cfg.DataLevel,
		})
		return err
	})
	if code, answered := verdict(err); answered && code == connect.CodeAlreadyExists && sent != nil {
		j.report(ctx, Progress{Err: fmt.Errorf("join: JoinStart: the leader holds a record of this node, from an exchange whose answer was lost: %w", err)})
		return sent, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("join: JoinStart: %w", err)
	}

	t, err := j.trust(resp, nonce)
	if err != nil {
		return nil, false, err
	}
	_, err = t.service.JoinReveal(ctx, &pb.JoinRevealRequest{JoinId: j.id.ID.String(), NodeNonce: nonce[:]})
	switch {
	case err == nil:
		return t, true, nil
	case ctx.Err() == nil && (answeredNotFound(err) || mendable(err)):
		j.report(ctx, Progress{Err: fmt.Errorf("join: JoinReveal ended without the leader's word that it holds this node's record: %w", err)})
		return t, false, nil
	}
	t.public.CloseIdleConnections()
	return nil, false, fmt.Errorf("join: JoinReveal: %w", err)
}

// verdict returns err's code, and true, if err is the answer of the server
// called, and false if it is the client's own.
func verdict(err error) (connect.Code, bool) {
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok || !ce.IsRemote() {
		return 0, false
	}
	return ce.Code(), true
}

// answeredNotFound reports whether err is the server's answer NotFound.
func answeredNotFound(err error) bool {
	code, answered := verdict(err)
	return answered && code == connect.CodeNotFound
}

// mendable reports whether calling again may mend err, a call's error:
// Unavailable, the server's answer or the client's own; or any other error
// of the client's own (not IsRemote), which means that no answer came, as
// when the connection is lost. Connect reports a connection lost while a
// stream waits as Internal, as it does a corrupt answer, so no code of the
// client's own tells the two apart. The one it does tell is an answer over
// the read limit (ResourceExhausted): calling again would bring it again.
func mendable(err error) bool {
	ce, ok := errors.AsType[*connect.Error](err)
	switch {
	case !ok:
		return false
	case ce.Code() == connect.CodeUnavailable:
		return true
	case ce.IsRemote():
		return false
	}
	return ce.Code() != connect.CodeResourceExhausted
}

// trust parses what JoinStart returned: the cluster CA, which must be one
// (ca.ParseClusterCA), the web CA, and the leader's nonce. It returns the
// code of the exchange, the proof for JoinAwait, and a client that trusts
// the cluster CA alone.
func (j *joiner) trust(resp *pb.JoinStartResponse, nonce joincode.Nonce) (*trusted, error) {
	clusterCA, err := ca.ParseClusterCA(resp.GetCaCertPem())
	if err != nil {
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
	caFingerprint := ca.CertFingerprint(clusterCA)
	code := joincode.Code(j.keys.Cert, j.keys.Wrap, j.keys.Web, caFingerprint, ca.CertFingerprint(webCA), nonce, leaderNonce)
	proof, err := proveAwait(j.id.CertKey, j.id.ID, caFingerprint)
	if err != nil {
		return nil, err
	}
	public, err := transport.PublicClient(j.cfg.Dialer, resp.GetCaCertPem(), j.cfg.Clock.Now)
	if err != nil {
		return nil, err
	}
	return &trusted{
		code:     code,
		proof:    proof,
		caPEM:    resp.GetCaCertPem(),
		webCAPEM: resp.GetWebCaCertPem(),
		webCA:    webCA,
		public:   public,
		service:  pbconnect.NewJoinServiceClient(connect.NewClient(connecthttp.NewTransport(public, "https://"+j.addr))),
	}, nil
}

// retry makes call, and makes it again after retryInterval for as long as
// it fails in a way that calling again may mend (mendable), reporting each
// failure, until ctx ends. It returns call's last error, or ctx's.
func (j *joiner) retry(ctx context.Context, call func() error) error {
	for {
		err := call()
		if !mendable(err) || ctx.Err() != nil {
			return err
		}
		j.report(ctx, Progress{Err: err})
		if !j.pause(ctx) {
			return ctx.Err()
		}
	}
}

// wait is one wait for the user's decision on the exchange t: what the
// leader has confirmed, and what the node has reported, of it.
type wait struct {
	t *trusted
	// confirmed is whether the leader has confirmed that it holds the node's
	// PENDING record, by its answer to JoinReveal or a PENDING from
	// JoinAwait.
	confirmed bool
	// shown is whether the last Progress reported was PENDING, with no
	// error.
	shown bool
}

// progress returns a Progress of state, with err, and with the exchange's
// code once the leader has confirmed it holds the node's record: before
// then the code may be one that the leader never saw.
func (w *wait) progress(state pb.JoinState, err error) Progress {
	p := Progress{State: state, Err: err}
	if w.confirmed {
		p.Code = w.t.code
	}
	return p
}

// await waits for the user's decision with JoinAwait, through the member,
// calling it again after a failure that calling again may mend (mendable),
// and returns the outcome. Until the leader has confirmed that it holds the
// node's PENDING record (confirmed), it may hold none: a JoinAwait answered
// NotFound means it does not, and await returns no outcome, but again,
// wrapping errBeginAgain. Once it has, NotFound means only that the record
// has not reached the leader, as when another node has begun to lead, and
// await calls again. Any other answer ends the join.
func (j *joiner) await(ctx context.Context, t *trusted, confirmed bool) (outcome Progress, again error) {
	w := &wait{t: t, confirmed: confirmed}
	if confirmed {
		j.report(ctx, w.progress(pb.JoinState_JOIN_STATE_PENDING, nil))
		w.shown = true
	}
	for {
		p, err := j.awaitOnce(ctx, w)
		if err == nil {
			return p, nil
		}
		if ctx.Err() != nil {
			return w.progress(pb.JoinState_JOIN_STATE_UNSPECIFIED, ctx.Err()), nil
		}
		notFound := answeredNotFound(err)
		switch {
		case notFound && !w.confirmed:
			return Progress{}, fmt.Errorf("%w: %w", errBeginAgain, err)
		case !notFound && !mendable(err):
			return w.progress(pb.JoinState_JOIN_STATE_UNSPECIFIED, fmt.Errorf("join: JoinAwait: %w", err)), nil
		}
		err = fmt.Errorf("join: waiting for the decision: %w", err)
		if w.confirmed {
			j.report(ctx, w.progress(pb.JoinState_JOIN_STATE_PENDING, err))
		} else {
			j.report(ctx, w.progress(pb.JoinState_JOIN_STATE_UNSPECIFIED, err))
		}
		w.shown = false
		if !j.pause(ctx) {
			return w.progress(pb.JoinState_JOIN_STATE_UNSPECIFIED, ctx.Err()), nil
		}
	}
}

// awaitOnce calls JoinAwait once, with the proof of the node's key, and
// returns the outcome it delivers, or the error with which it ended before
// one.
func (j *joiner) awaitOnce(ctx context.Context, w *wait) (Progress, error) {
	// The call's own CallInfo, from which decision reads who answered.
	ctx, _ = connect.NewClientContext(ctx)
	stream, err := w.t.service.JoinAwait(ctx, &pb.JoinAwaitRequest{JoinId: j.id.ID.String(), Signature: w.t.proof})
	if err != nil {
		return Progress{}, err
	}
	outcome, err := j.decision(ctx, w, stream)
	if closeErr := stream.Close(); closeErr != nil {
		// Closing only releases the stream, once the call has ended, with
		// an outcome or the error that ended it first; that is the call's
		// result. A failure to release it cannot change that result: an
		// APPROVED that was received and checked has saved the node's
		// certificates, and must stand. So it is only logged.
		j.cfg.Log.Debug("join: the JoinAwait stream did not close; the call's result stands", "err", closeErr)
	}
	return outcome, err
}

// decision receives stream's messages until the decision, and returns the
// outcome. A PENDING confirms that the leader holds the node's record, and
// is reported unless it was the last Progress. A stream that the server ends
// before the decision, with no error, ends the join: the server answered,
// and with nothing the join can go on with. ctx is the call's, which
// connect.NewClientContext made, so that the member that sends APPROVED is
// known by the certificates it presented (answerer).
func (j *joiner) decision(ctx context.Context, w *wait, stream pbconnect.JoinServiceJoinAwaitClientStream) (Progress, error) {
	for {
		msg, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return w.progress(pb.JoinState_JOIN_STATE_UNSPECIFIED, errors.New("join: JoinAwait ended before the decision")), nil
		}
		if err != nil {
			return Progress{}, err
		}
		switch msg.GetState() {
		case pb.JoinState_JOIN_STATE_PENDING:
			w.confirmed = true
			if !w.shown {
				j.report(ctx, w.progress(pb.JoinState_JOIN_STATE_PENDING, nil))
				w.shown = true
			}
		case pb.JoinState_JOIN_STATE_APPROVED:
			w.confirmed = true
			via, err := j.approved(w.t, msg, answerer(ctx))
			if err != nil {
				return w.progress(pb.JoinState_JOIN_STATE_UNSPECIFIED, err), nil
			}
			p := w.progress(pb.JoinState_JOIN_STATE_APPROVED, nil)
			p.Via = via
			return p, nil
		case pb.JoinState_JOIN_STATE_REJECTED:
			p := w.progress(pb.JoinState_JOIN_STATE_REJECTED, fmt.Errorf("%w: %s", ErrRejected, msg.GetReason()))
			p.Reason = msg.GetReason()
			return p, nil
		default:
			return w.progress(pb.JoinState_JOIN_STATE_UNSPECIFIED, fmt.Errorf("join: JoinAwait sent the state %v", msg.GetState())), nil
		}
	}
}

// answerer returns the certificates that the member answering the call of
// ctx presented, once its answer has arrived, or nil if it presented none.
// ctx must be one that connect.NewClientContext made for the call.
func answerer(ctx context.Context) []*x509.Certificate {
	info, ok := connecthttp.ClientInfoForContext(ctx)
	if !ok || info.TLS() == nil {
		return nil
	}
	return info.TLS().PeerCertificates
}

// approved checks APPROVED, and saves what it delivers: the node's
// certificates; the cluster's node records: for a leader-eligible node as
// its store, and for a worker, which holds no store, as its member list,
// members.json (saveFirstMembers); the address the join called, as the last
// known address of the member that sent APPROVED, in peers.json, so that a
// node that starts again before it hears from any member reaches the cluster
// through it; and last, the node's priority, in
// node.json, which tells the node as it starts which of the two it holds
// (spec §6). The node's own record must be APPROVED with its keys; its
// certificates must pass issuedTo's checks against the cluster's CAs and
// those records. sender is the certificates that the member that sent
// APPROVED presented, which must name an approved member (sentBy): approved
// returns that member.
func (j *joiner) approved(t *trusted, msg *pb.JoinAwaitResponse, sender []*x509.Certificate) (uuid.UUID, error) {
	members, nodes, err := checkMembers("APPROVED carries", msg.GetMembers())
	if err != nil {
		return uuid.Nil, err
	}
	own, ok := nodes[j.id.ID]
	switch {
	case !ok:
		return uuid.Nil, fmt.Errorf("join: APPROVED carries no node record of this node, %s", j.id.ID)
	case own.GetState() != pb.NodeState_NODE_STATE_APPROVED:
		return uuid.Nil, fmt.Errorf("join: APPROVED carries this node's record as %v", own.GetState())
	case !bytes.Equal(own.GetCertPublicKey(), j.keys.Cert) || !bytes.Equal(own.GetWrapPublicKey(), j.keys.Wrap) || !bytes.Equal(own.GetWebPublicKey(), j.keys.Web):
		return uuid.Nil, errors.New("join: APPROVED carries this node's record with keys other than this node's")
	}
	to := issuedTo{id: j.id.ID, webKey: &j.id.WebKey.PublicKey, caPEM: t.caPEM, webCA: t.webCA, members: lookupIn(nodes), now: j.cfg.Clock.Now}
	if err := to.check("APPROVED carries", msg.GetNodeCertPem(), msg.GetWebCertPem()); err != nil {
		return uuid.Nil, err
	}
	via, err := j.sentBy(t, nodes, sender)
	if err != nil {
		return uuid.Nil, err
	}
	if err := nodefiles.SaveCerts(j.cfg.Dir, nodefiles.Certs{Node: msg.GetNodeCertPem(), Web: msg.GetWebCertPem(), CA: t.caPEM, WebCA: t.webCAPEM}); err != nil {
		return uuid.Nil, err
	}
	if own.GetPriority() == pb.Priority_PRIORITY_NEVER {
		err = j.saveFirstMembers(nodes)
	} else {
		err = j.seed(members)
	}
	if err != nil {
		return uuid.Nil, err
	}
	if err := nodefiles.SavePeers(j.cfg.Dir, []nodefiles.Peer{{ID: via, Addr: j.addr}}); err != nil {
		return uuid.Nil, err
	}
	return via, nodefiles.SavePriority(j.cfg.Dir, own.GetPriority())
}

// sentBy returns the member that answered at j.addr and sent APPROVED: the
// one whose node certificate, of sender, passes the peer checks against
// nodes, the node records APPROVED carries: an approved member, with its
// recorded key.
func (j *joiner) sentBy(t *trusted, nodes map[uuid.UUID]*pb.NodeRecord, sender []*x509.Certificate) (uuid.UUID, error) {
	if len(sender) == 0 {
		return uuid.Nil, fmt.Errorf("join: APPROVED came from the member at %s with no certificate of it", j.addr)
	}
	verify, err := ca.VerifyPeer(t.caPEM, lookupIn(nodes), j.cfg.Clock.Now, false)
	if err != nil {
		return uuid.Nil, fmt.Errorf("join: %w", err)
	}
	raw := make([][]byte, len(sender))
	for i, cert := range sender {
		raw[i] = cert.Raw
	}
	if err := verify(raw); err != nil {
		return uuid.Nil, fmt.Errorf("join: the member at %s that sent APPROVED: %w", j.addr, err)
	}
	via, err := ca.PeerID(sender[0])
	if err != nil {
		return uuid.Nil, fmt.Errorf("join: the member at %s that sent APPROVED: %w", j.addr, err)
	}
	return via, nil
}

// saveFirstMembers saves a worker's first member list, members.json: nodes,
// the node records APPROVED carries, as memberEntries gives them.
func (j *joiner) saveFirstMembers(nodes map[uuid.UUID]*pb.NodeRecord) error {
	return nodefiles.SaveMembers(j.cfg.Dir, memberEntries(nodes))
}

// checkMembers checks node records that where says came, as in "APPROVED
// carries": each must be a live node record that records.Check accepts
// (replication.FromProto), and no node may have two. It returns them as
// store records, and decoded, by node.
func checkMembers(where string, members []*pb.Record) ([]store.Record, map[uuid.UUID]*pb.NodeRecord, error) {
	recs := make([]store.Record, len(members))
	nodes := make(map[uuid.UUID]*pb.NodeRecord, len(members))
	for i, m := range members {
		r, err := replication.FromProto(m)
		if err != nil {
			return nil, nil, fmt.Errorf("join: %s %w", where, err)
		}
		if r.Key.Kind != store.KindNode || r.Deleted {
			return nil, nil, fmt.Errorf("join: %s %s/%s, which is not a live node record", where, r.Key.Kind, r.Key.ID)
		}
		n := &pb.NodeRecord{}
		if err := proto.Unmarshal(r.Value, n); err != nil {
			return nil, nil, fmt.Errorf("join: %s node record %s: %w", where, r.Key.ID, err)
		}
		// records.Check, in FromProto, checked that the key is a UUID in
		// canonical form.
		id := uuid.MustParse(r.Key.ID)
		if _, twice := nodes[id]; twice {
			return nil, nil, fmt.Errorf("join: %s node record %s twice", where, id)
		}
		recs[i] = r
		nodes[id] = n
	}
	return recs, nodes, nil
}

// lookupIn is the member lookup of the peer checks (ca.VerifyPeer), as
// records.Membership answers it for nodes, node records by node.
func lookupIn(nodes map[uuid.UUID]*pb.NodeRecord) ca.MemberLookup {
	return func(id uuid.UUID) ca.Membership {
		n := nodes[id] // nil if none, whose state is NODE_STATE_UNSPECIFIED
		return records.Membership(n.GetState(), n.GetCertPublicKey())
	}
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
