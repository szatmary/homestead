package clustertest

import (
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// Joining (spec §11). A test joins a new node with join (harness.go), which
// runs join.Join as `homestead join` does, and decides the join on the leader
// with Approve or Reject, as the web page will.

// nodeKey is the store key of node id's record.
func nodeKey(id uuid.UUID) store.Key { return store.Key{Kind: store.KindNode, ID: id.String()} }

// pendingRecord returns the PENDING record of node id in n's store.
func pendingRecord(t *testing.T, n *Node, id uuid.UUID) *pb.NodeRecord {
	t.Helper()
	rec, ok, err := records.Node(n.Core.Store(), id)
	if err != nil || !ok {
		t.Fatalf("%s holds no record of the joining node %s: %v", n.Name, id, err)
	}
	if rec.GetState() != pb.NodeState_NODE_STATE_PENDING {
		t.Fatalf("%s records the joining node as %v, want PENDING", n.Name, rec.GetState())
	}
	return rec
}

// pending returns the join's next progress, which must be PENDING with its
// code and no error.
func (c *Cluster) pending(progress <-chan join.Progress) join.Progress {
	c.t.Helper()
	p := c.nextProgress(progress)
	if p.State != pb.JoinState_JOIN_STATE_PENDING || p.Err != nil || len(p.Code) != 6 {
		c.t.Fatalf("the joining node reports %v, code %q, %v; want PENDING with a six-digit code", p.State, p.Code, p.Err)
	}
	return p
}

// approved waits for the join's outcome, which must be APPROVED, and for its
// progress to end. It returns the outcome.
func (c *Cluster) approved(progress <-chan join.Progress) join.Progress {
	c.t.Helper()
	p := c.nextProgress(progress)
	if p.State != pb.JoinState_JOIN_STATE_APPROVED || p.Err != nil {
		c.t.Fatalf("the joining node reports %v, %v; want APPROVED", p.State, p.Err)
	}
	c.Eventually(c.joinEnded(progress), "the join's progress does not end after APPROVED")
	return p
}

// rejected waits for the join's outcome, which must be REJECTED, saying why,
// and for its progress to end. It returns the outcome.
func (c *Cluster) rejected(progress <-chan join.Progress) join.Progress {
	c.t.Helper()
	p := c.nextProgress(progress)
	if p.State != pb.JoinState_JOIN_STATE_REJECTED || !errors.Is(p.Err, join.ErrRejected) {
		c.t.Fatalf("the joining node reports %v, %v; want REJECTED with join.ErrRejected", p.State, p.Err)
	}
	c.Eventually(c.joinEnded(progress), "the join's progress does not end after REJECTED")
	return p
}

// memberLookup is the member lookup of the peer checks (ca.VerifyPeer), as
// n's store answers it.
func memberLookup(t *testing.T, n *Node) ca.MemberLookup {
	return func(id uuid.UUID) ca.Membership {
		rec, _, err := records.Node(n.Core.Store(), id)
		if err != nil {
			t.Errorf("%s's record of %s: %v", n.Name, id, err)
		}
		return records.Membership(rec.GetState(), rec.GetCertPublicKey())
	}
}

// certDER returns the DER of the one certificate in certPEM.
func certDER(t *testing.T, certPEM []byte) []byte {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		t.Fatalf("no PEM certificate in %q", certPEM)
	}
	return block.Bytes
}

// nodeCertificate returns n's node certificate, with its key, as n presents
// it.
func nodeCertificate(t *testing.T, n *Node) *tls.Certificate {
	t.Helper()
	certs, err := nodefiles.LoadCerts(n.dir)
	if err != nil {
		t.Fatal(err)
	}
	id, err := nodefiles.LoadIdentity(n.dir)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{certDER(t, certs.Node)}, PrivateKey: id.CertKey}
}

// peerService returns a PeerService client that calls the node at addr
// from the address from, presenting cert, and checks the server against the
// cluster CA and the member list of checker's store.
func (c *Cluster) peerService(t *testing.T, from string, cert *tls.Certificate, checker *Node, addr string) pbconnect.PeerServiceClient {
	t.Helper()
	return peerServiceOver(c.nodeClient(t, from, cert, checker), addr)
}

// nodeClient returns a node client that calls from the address from,
// presenting cert, and checks the server against the cluster CA and the
// member list of checker's store.
func (c *Cluster) nodeClient(t *testing.T, from string, cert *tls.Certificate, checker *Node) *http.Client {
	t.Helper()
	caPEM, _ := checker.Core.CACertificates()
	verify, err := ca.VerifyPeer(caPEM, memberLookup(t, checker), checker.clock.Now, false)
	if err != nil {
		t.Fatal(err)
	}
	client := transport.NodeClient(c.net.dialer(from),
		func() (*tls.Certificate, error) { return cert, nil },
		func(bool) func([][]byte) error { return verify })
	t.Cleanup(client.CloseIdleConnections)
	return client
}

// peerServiceOver returns the PeerService client of the node at addr, over
// client.
func peerServiceOver(client *http.Client, addr string) pbconnect.PeerServiceClient {
	return pbconnect.NewPeerServiceClient(connect.NewClient(connecthttp.NewTransport(client, "https://"+addr)))
}

func TestJoinApproveProducesMember(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		n := c.newNode(2)
		progress, id := c.join(t.Context(), n, leader.addr)

		p := c.pending(progress)
		if rec := pendingRecord(t, leader, id); rec.GetJoinCode() != p.Code {
			t.Fatalf("the joining node shows code %s, the leader's PENDING record %s", p.Code, rec.GetJoinCode())
		}
		if err := leader.Core.Joins().Approve(id, pb.Priority_PRIORITY_NORMAL); err != nil {
			t.Fatal(err)
		}
		if p := c.approved(progress); p.Via != leader.Core.ID() {
			t.Errorf("APPROVED came through node %s, by the join's report, want the leader it joined through, %s", p.Via, leader.Core.ID())
		}

		certs, err := nodefiles.LoadCerts(n.dir)
		if err != nil {
			t.Fatal(err)
		}
		caPEM, webCAPEM := leader.Core.CACertificates()
		if !reflect.DeepEqual([][]byte{certs.CA, certs.WebCA}, [][]byte{caPEM, webCAPEM}) {
			t.Fatal("the new node saved CA certificates other than the cluster's")
		}
		verify, err := ca.VerifyPeer(caPEM, memberLookup(t, leader), n.clock.Now, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := verify([][]byte{certDER(t, certs.Node)}); err != nil {
			t.Errorf("the new node's certificate does not pass the peer checks: %v", err)
		}
		node, err := x509.ParseCertificate(certDER(t, certs.Node))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := ca.PeerID(node); err != nil || got != id {
			t.Errorf("the new node's certificate names node %s (%v), want %s", got, err, id)
		}
		web, err := x509.ParseCertificate(certDER(t, certs.Web))
		if err != nil {
			t.Fatal(err)
		}
		webCA, err := x509.ParseCertificate(certDER(t, webCAPEM))
		if err != nil {
			t.Fatal(err)
		}
		if err := web.CheckSignatureFrom(webCA); err != nil {
			t.Errorf("the new node's web certificate is not from the web CA: %v", err)
		}
		savedPriority(t, n, pb.Priority_PRIORITY_NORMAL)

		c.Start(n)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, n), "the new member does not take the first node to lead")
		c.Eventually(c.storesEqual(leader, n), "the new member's store does not come to match the leader's")
	})
}

func TestJoinRejected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		n := c.newNode(2)
		progress, id := c.join(t.Context(), n, leader.addr)
		c.pending(progress)

		if err := leader.Core.Joins().Reject(id); err != nil {
			t.Fatal(err)
		}
		if p := c.rejected(progress); !strings.Contains(p.Reason, "rejected") || !strings.Contains(p.Err.Error(), p.Reason) {
			t.Errorf("the outcome gives the reason %q, and the error %q; want the leader's reason, saying the node was rejected, in both", p.Reason, p.Err)
		}
		if _, ok, err := leader.Core.Store().Get(nodeKey(id)); err != nil || ok {
			t.Errorf("the leader holds a live record of the rejected node: %v, %v", ok, err)
		}
		if _, err := nodefiles.LoadIdentity(n.dir); !errors.Is(err, nodefiles.ErrNoIdentity) {
			t.Errorf("the rejected node's identity = %v, want it removed (nodefiles.ErrNoIdentity), so the machine can try again", err)
		}
	})
}

func TestPendingExpiresAfterOneHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		n := c.newNode(2)
		progress, id := c.join(t.Context(), n, leader.addr)
		c.pending(progress)

		c.Advance(time.Hour - time.Minute)
		pendingRecord(t, leader, id)
		c.Advance(2 * time.Minute) // past the hour, and housekeeping's next run
		if p := c.rejected(progress); !strings.Contains(p.Reason, "expired") {
			t.Errorf("the outcome gives the reason %q, which does not say the pending join may have expired", p.Reason)
		}
		if _, ok, err := leader.Core.Store().Get(nodeKey(id)); err != nil || ok {
			t.Errorf("the leader holds a live record of the expired join: %v, %v", ok, err)
		}
	})
}

// A member that does not lead relays the join to the leader, which holds the
// exchange and writes the PENDING record.
func TestJoinViaNonLeaderIsRelayed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, member), "the first node does not lead")

		n := c.newNode(2)
		progress, id := c.join(t.Context(), n, member.addr)
		p := c.pending(progress)
		rec := pendingRecord(t, leader, id)
		if rec.GetJoinCode() != p.Code {
			t.Fatalf("the joining node shows code %s, the leader's PENDING record %s", p.Code, rec.GetJoinCode())
		}
		if by := held(t, leader, nodeKey(id)).Stamp.Node; by != leader.Core.ID() {
			t.Fatalf("the PENDING record was written by %s, want the leader, %s", by, leader.Core.ID())
		}
		// Only the leader decides on a join: the member refuses, naming it.
		for name, decide := range map[string]func() error{
			"Approve": func() error { return member.Core.Joins().Approve(id, pb.Priority_PRIORITY_NORMAL) },
			"Reject":  func() error { return member.Core.Joins().Reject(id) },
		} {
			if err := decide(); !errors.Is(err, daemon.ErrNotLeader) || !strings.Contains(err.Error(), leader.Core.ID().String()) {
				t.Errorf("%s on the member = %v, want daemon.ErrNotLeader naming the leader, %s", name, err, leader.Core.ID())
			}
		}
		if err := leader.Core.Joins().Approve(id, pb.Priority_PRIORITY_NORMAL); err != nil {
			t.Fatal(err)
		}
		if p := c.approved(progress); p.Via != member.Core.ID() {
			t.Errorf("APPROVED came through node %s, by the join's report, want the member the join called, %s", p.Via, member.Core.ID())
		}
		c.Start(n)
		c.Eventually(c.storesEqual(leader, member, n), "the relayed node's store does not come to match the leader's")
	})
}

// If the leader changes while a join waits, the stream that the member relays
// ends; the joining node asks again through the same member, which now leads,
// and the new leader delivers the approval.
func TestJoinSurvivesALeaderChangeWhilePending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init() // NORMAL, tier 2
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.Advance(probation + oneRound)
		c.Eventually(leads(leader, leader, member), "the first node does not lead")

		n := c.newNode(2)
		progress, id := c.join(t.Context(), n, member.addr)
		c.pending(progress)
		c.Eventually(holds(t, member, nodeKey(id)), "the PENDING record does not reach the member")

		updateNode(t, leader, member, func(rec *pb.NodeRecord) { rec.Priority = pb.Priority_PRIORITY_PREFER })
		c.Eventually(leads(member, leader, member), "the member made PREFER does not lead")
		c.Advance(oneRound) // the old leader looks, sees it no longer leads, and ends the wait

		if p := c.nextProgress(progress); p.State != pb.JoinState_JOIN_STATE_PENDING || p.Err == nil {
			t.Fatalf("the joining node reports %v, %v; want the end of its wait reported, still PENDING", p.State, p.Err)
		}
		c.Advance(5 * time.Second) // past the joining node's pause before it asks again
		c.pending(progress)        // the wait goes on, through the new leader
		if err := member.Core.Joins().Approve(id, pb.Priority_PRIORITY_NORMAL); err != nil {
			t.Fatal(err)
		}
		c.approved(progress)
	})
}

// A member that loses its connection to the leader while it relays a wait
// answers Unavailable: the leader gave no answer, and the joining node calls
// again.
func TestJoinWaitsOnWhenTheRelayLosesTheLeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, member), "the first node does not lead")

		n := c.newNode(2)
		progress, id := c.join(t.Context(), n, member.addr)
		shown := c.pending(progress)
		synctest.Wait() // the joining node's JoinAwait reaches the leader, through the member
		if err := c.net.setCut(member.addr, leader.addr, true); err != nil {
			t.Fatal(err)
		}
		p := c.nextProgress(progress)
		if p.State != pb.JoinState_JOIN_STATE_PENDING || connect.CodeOf(p.Err) != connect.CodeUnavailable {
			t.Fatalf("the joining node reports %v, %v; want the lost wait reported as %v, still PENDING", p.State, p.Err, connect.CodeUnavailable)
		}
		if err := c.net.setCut(member.addr, leader.addr, false); err != nil {
			t.Fatal(err)
		}
		c.Advance(5 * time.Second) // past the joining node's pause
		if p := c.pending(progress); p.Code != shown.Code {
			t.Fatalf("the joining node shows code %s once it calls again, want %s", p.Code, shown.Code)
		}
		if err := leader.Core.Joins().Approve(id, pb.Priority_PRIORITY_NORMAL); err != nil {
			t.Fatal(err)
		}
		c.approved(progress)
	})
}

// relaying is what a relay in the middle of the join does to the calls it
// passes on.
type relaying struct {
	// cert is the node certificate the relay presents: one from the
	// cluster CA, or from a CA of its own when it substitutes the cluster CA.
	cert *tls.Certificate
	// request and response, if set, change a JoinStart and its answer: the
	// substitutions that the codes must show.
	request  func(*pb.JoinStartRequest)
	response func(*pb.JoinStartResponse)
	// revealed, if set, runs once the member has answered a JoinReveal,
	// before the relay passes the answer on.
	revealed func()
	// answer, if set, may answer the relay's JoinAwait calls in the place of
	// the member: call counts them, from 1. It returns false to pass the call
	// on.
	answer func(call int, stream pbconnect.JoinServiceJoinAwaitServerStream) (answered bool, err error)
}

// A relay sits between the joining node and the leader, and substitutes, in
// turn, each of the joining node's three public keys, the cluster CA, and
// the web CA: each time the code the joining node shows differs from the
// code in the leader's PENDING record. A relay that substitutes nothing
// leaves them equal. When the relay substitutes the certificate key, or the
// cluster CA, the leader also refuses the joining node's JoinAwait: its proof
// is by a key other than the record's, or names another CA.
func TestTamperedExchangeShowsDifferentCodes(t *testing.T) { // spec §17 [7]
	attacker, err := nodefiles.NewIdentity("attacker")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := attacker.PublicKeys()
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		tamper       func(t *testing.T, leader *Node) relaying
		equal        bool
		proofRefused bool
	}{
		"nothing substituted": {
			tamper: func(t *testing.T, leader *Node) relaying {
				return relaying{cert: nodeCertificate(t, leader)}
			},
			equal: true,
		},
		"the certificate key": {
			tamper: func(t *testing.T, leader *Node) relaying {
				return relaying{cert: nodeCertificate(t, leader), request: func(r *pb.JoinStartRequest) { r.CertPublicKey = keys.Cert }}
			},
			proofRefused: true,
		},
		"the wrapping key": {tamper: func(t *testing.T, leader *Node) relaying {
			return relaying{cert: nodeCertificate(t, leader), request: func(r *pb.JoinStartRequest) { r.WrapPublicKey = keys.Wrap }}
		}},
		"the web key": {tamper: func(t *testing.T, leader *Node) relaying {
			return relaying{cert: nodeCertificate(t, leader), request: func(r *pb.JoinStartRequest) { r.WebPublicKey = keys.Web }}
		}},
		"the cluster CA": {proofRefused: true, tamper: func(t *testing.T, leader *Node) relaying {
			now := leader.clock.Now()
			caPEM, caKey, err := ca.Create(now)
			if err != nil {
				t.Fatal(err)
			}
			key, err := mldsa.GenerateKey(mldsa.MLDSA65())
			if err != nil {
				t.Fatal(err)
			}
			certPEM, err := ca.SignNode(caPEM, caKey, key.PublicKey(), uuid.New(), "relay", now)
			if err != nil {
				t.Fatal(err)
			}
			return relaying{
				cert:     &tls.Certificate{Certificate: [][]byte{certDER(t, certPEM)}, PrivateKey: key},
				response: func(r *pb.JoinStartResponse) { r.CaCertPem = caPEM },
			}
		}},
		"the web CA": {tamper: func(t *testing.T, leader *Node) relaying {
			webCAPEM, _, err := ca.CreateWebCA(leader.clock.Now())
			if err != nil {
				t.Fatal(err)
			}
			return relaying{cert: nodeCertificate(t, leader), response: func(r *pb.JoinStartResponse) { r.WebCaCertPem = webCAPEM }}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := New(t)
				leader := c.Init()
				relay := c.startRelay(t, leader, tc.tamper(t, leader))
				n := c.newNode(2)
				ctx, stop := context.WithCancel(t.Context())
				progress, id := c.join(ctx, n, relay)

				p := c.pending(progress)
				if code := pendingRecord(t, leader, id).GetJoinCode(); (code == p.Code) != tc.equal {
					t.Errorf("the joining node shows code %s, the leader's PENDING record %s; want them equal: %v", p.Code, code, tc.equal)
				}
				if tc.proofRefused {
					if p := c.nextProgress(progress); connect.CodeOf(p.Err) != connect.CodePermissionDenied || p.State != pb.JoinState_JOIN_STATE_UNSPECIFIED {
						t.Errorf("the joining node reports %v, %v; want the leader's refusal of its proof (%v) to end the join", p.State, p.Err, connect.CodePermissionDenied)
					}
					c.Eventually(c.joinEnded(progress), "the join does not end once its proof is refused")
				}
				stop()
				c.Eventually(c.joinEnded(progress), "the join does not end with its context")
			})
		})
	}
}

// relayAddr is the address of the relay of TestTamperedExchangeShowsDifferentCodes.
const relayAddr = "relay.test:7443"

// startRelay starts, at relayAddr, a relay in the middle of the join
// exchange with member, which passes the calls on as how says, until the
// test ends. It returns the relay's address.
func (c *Cluster) startRelay(t *testing.T, member *Node, how relaying) string {
	t.Helper()
	caPEM, _ := member.Core.CACertificates()
	trusted, err := transport.PublicClient(c.net.dialer(relayAddr), caPEM, member.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	bootstrap := transport.BootstrapClient(c.net.dialer(relayAddr))
	toMember := func(client *http.Client) pbconnect.JoinServiceClient {
		return pbconnect.NewJoinServiceClient(connect.NewClient(connecthttp.NewTransport(client, "https://"+member.addr)))
	}
	rpc := connect.NewServer()
	pbconnect.RegisterJoinServiceHandler(rpc, &relay{relaying: how, start: toMember(bootstrap), rest: toMember(trusted)})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)

	log := slog.New(slog.NewTextHandler(&nodeLog{t: t}, nil)).With("node", "relay")
	source := func() (*tls.Certificate, error) { return how.cert, nil }
	takesNoNodes := func([][]byte) (uuid.UUID, *x509.Certificate, error) {
		return uuid.Nil, nil, errors.New("the relay takes no node connections")
	}
	srv := &http.Server{
		Handler:   mux,
		TLSConfig: transport.ServerTLS(source, source, takesNoNodes, log, c.clock),
		ErrorLog:  slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	ln, err := c.net.listen(relayAddr)
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
		bootstrap.CloseIdleConnections()
		trusted.CloseIdleConnections()
	})
	return relayAddr
}

// relay is the JoinService of startRelay: it passes JoinStart on with the
// bootstrap client, and the other calls with a client that trusts the
// cluster CA, as its relaying says.
type relay struct {
	relaying
	start, rest pbconnect.JoinServiceClient
	awaits      atomic.Int32 // the JoinAwait calls taken
}

func (r *relay) JoinStart(ctx context.Context, req *pb.JoinStartRequest) (*pb.JoinStartResponse, error) {
	if r.request != nil {
		r.request(req)
	}
	resp, err := r.start.JoinStart(ctx, req)
	if err != nil {
		return nil, relayed(err)
	}
	if r.response != nil {
		r.response(resp)
	}
	return resp, nil
}

func (r *relay) JoinReveal(ctx context.Context, req *pb.JoinRevealRequest) (*pb.JoinRevealResponse, error) {
	resp, err := r.rest.JoinReveal(ctx, req)
	if err != nil {
		return nil, relayed(err)
	}
	if r.revealed != nil {
		r.revealed()
	}
	return resp, nil
}

func (r *relay) JoinAwait(ctx context.Context, req *pb.JoinAwaitRequest, stream pbconnect.JoinServiceJoinAwaitServerStream) error {
	call := int(r.awaits.Add(1))
	if r.answer != nil {
		if answered, err := r.answer(call, stream); answered {
			return err
		}
	}
	upstream, err := r.rest.JoinAwait(ctx, req)
	if err != nil {
		return relayed(err)
	}
	defer upstream.Close()
	for {
		msg, err := upstream.Receive()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return relayed(err)
		}
		if err := stream.Send(msg); err != nil {
			return err
		}
	}
}

// relayed is err, from the member, as the relay's own error.
func relayed(err error) error {
	return connect.NewError(connect.CodeOf(err), "relay: "+err.Error()).WithCause(err)
}

// A JoinReveal whose answer is lost after the leader wrote the PENDING record
// does not end the join: the joining node asks JoinAwait, with the proof of
// its key, finds its record, and goes on with the code it computed. The
// leader writes no second record.
func TestLostRevealReplyStillJoins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		n := c.newNode(2)
		relay := c.startRelay(t, leader, relaying{
			cert: nodeCertificate(t, leader),
			// The leader has answered: the relay cuts its link with the
			// joining node, which closes the call before the answer is sent.
			revealed: func() {
				if err := c.net.setCut(n.addr, relayAddr, true); err != nil {
					t.Error(err)
				}
			},
		})
		progress, id := c.join(t.Context(), n, relay)
		c.Eventually(holds(t, leader, nodeKey(id)), "the leader does not write the PENDING record")
		written := held(t, leader, nodeKey(id))
		if err := c.net.setCut(n.addr, relayAddr, false); err != nil {
			t.Fatal(err)
		}

		p := c.nextProgress(progress)
		if p.Err == nil || !strings.Contains(p.Err.Error(), "JoinReveal") {
			t.Fatalf("the joining node reports %v, %v; want the loss of JoinReveal's answer", p.State, p.Err)
		}
		for ; p.Err != nil; p = c.nextProgress(progress) {
			if p.State != pb.JoinState_JOIN_STATE_UNSPECIFIED || p.Code != "" {
				t.Fatalf("the joining node reports %v, code %q, %v; want no state and no code until it finds its record", p.State, p.Code, p.Err)
			}
		}
		if p.State != pb.JoinState_JOIN_STATE_PENDING || p.Code != pendingRecord(t, leader, id).GetJoinCode() {
			t.Fatalf("the joining node reports %v, code %q; want PENDING with the code of the leader's record, %s", p.State, p.Code, pendingRecord(t, leader, id).GetJoinCode())
		}
		if now := held(t, leader, nodeKey(id)); now.Stamp != written.Stamp {
			t.Fatalf("the PENDING record was written again, at %v; want it as the reveal wrote it, at %v", now.Stamp, written.Stamp)
		}
		if err := leader.Core.Joins().Approve(id, pb.Priority_PRIORITY_NORMAL); err != nil {
			t.Fatal(err)
		}
		if outcome := c.approved(progress); outcome.Code != p.Code {
			t.Fatalf("the joining node reports APPROVED with code %q, want the code it showed, %s", outcome.Code, p.Code)
		}
	})
}

// A joining node whose JoinReveal answer is lost, and whose JoinAwait then
// finds no record, begins the exchange again. The leader refuses that
// JoinStart with AlreadyExists, as it holds the node's PENDING record: the
// joining node goes on with the first exchange, and its code.
func TestJoinStartRefusedForItsOwnRecordGoesOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		n := c.newNode(2)
		relay := c.startRelay(t, leader, relaying{
			cert: nodeCertificate(t, leader),
			revealed: func() {
				if err := c.net.setCut(n.addr, relayAddr, true); err != nil {
					t.Error(err)
				}
			},
			// The first JoinAwait finds no record, as when it reaches a
			// leader that the PENDING record has not reached yet.
			answer: func(call int, _ pbconnect.JoinServiceJoinAwaitServerStream) (bool, error) {
				if call > 1 {
					return false, nil
				}
				return true, connect.NewError(connect.CodeNotFound, "relay: the leader holds no record of this node")
			},
		})
		progress, id := c.join(t.Context(), n, relay)
		c.Eventually(holds(t, leader, nodeKey(id)), "the leader does not write the PENDING record")
		written := held(t, leader, nodeKey(id))
		if err := c.net.setCut(n.addr, relayAddr, false); err != nil {
			t.Fatal(err)
		}

		for _, step := range []string{"JoinReveal", "beginning the exchange again", "JoinStart: the leader holds a record of this node"} {
			p := c.nextProgress(progress)
			if p.Err == nil || !strings.Contains(p.Err.Error(), step) || p.State != pb.JoinState_JOIN_STATE_UNSPECIFIED || p.Code != "" {
				t.Fatalf("the joining node reports %v, code %q, %v; want no state, no code, and an error saying %q", p.State, p.Code, p.Err, step)
			}
			c.Advance(5 * time.Second) // past the joining node's pause, where it makes one
		}
		p := c.pending(progress)
		if want := pendingRecord(t, leader, id).GetJoinCode(); p.Code != want {
			t.Fatalf("the joining node shows code %s, want the code of the leader's record, %s", p.Code, want)
		}
		if now := held(t, leader, nodeKey(id)); now.Stamp != written.Stamp {
			t.Fatalf("the PENDING record was written again, at %v; want it as the reveal wrote it, at %v", now.Stamp, written.Stamp)
		}
		if err := leader.Core.Joins().Approve(id, pb.Priority_PRIORITY_NORMAL); err != nil {
			t.Fatal(err)
		}
		if outcome := c.approved(progress); outcome.Code != p.Code {
			t.Fatalf("the joining node reports APPROVED with code %q, want the code it showed, %s", outcome.Code, p.Code)
		}
	})
}

// The joining node calls JoinAwait again only after a failure that calling
// again may mend: Unavailable, NotFound once the leader has confirmed that it
// holds the node's record, or a call that ended without an answer. Any other
// answer ends the join, one the joining node cannot take included: calling
// again would bring it again.
func TestJoinAwaitIsCalledAgainOnlyWhenThatMayMend(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func(c *Cluster, n *Node, stream pbconnect.JoinServiceJoinAwaitServerStream) error
		// says is what the error that ends the join says, and code its code;
		// a join that is not ended waits on.
		says string
		code connect.Code
	}{
		"Unavailable": {answer: func(*Cluster, *Node, pbconnect.JoinServiceJoinAwaitServerStream) error {
			return connect.NewError(connect.CodeUnavailable, "relay: the leader changed")
		}},
		"NotFound, once the leader confirmed the record": {answer: func(*Cluster, *Node, pbconnect.JoinServiceJoinAwaitServerStream) error {
			return connect.NewError(connect.CodeNotFound, "relay: the record has not reached the leader")
		}},
		"no answer": {answer: func(c *Cluster, n *Node, _ pbconnect.JoinServiceJoinAwaitServerStream) error {
			// The link fails, and is mended, before the relay answers.
			return errors.Join(c.net.setCut(n.addr, relayAddr, true), c.net.setCut(n.addr, relayAddr, false))
		}},
		"Internal": {
			answer: func(*Cluster, *Node, pbconnect.JoinServiceJoinAwaitServerStream) error {
				return connect.NewError(connect.CodeInternal, "relay: the leader's store is corrupt")
			},
			says: "the leader's store is corrupt", code: connect.CodeInternal,
		},
		"an end before the decision": {
			answer: func(*Cluster, *Node, pbconnect.JoinServiceJoinAwaitServerStream) error { return nil },
			says:   "ended before the decision", code: connect.CodeUnknown,
		},
		"an answer over the read limit": {
			answer: func(_ *Cluster, _ *Node, stream pbconnect.JoinServiceJoinAwaitServerStream) error {
				return stream.Send(&pb.JoinAwaitResponse{State: pb.JoinState_JOIN_STATE_PENDING, Reason: strings.Repeat("x", 4<<20)})
			},
			says: "larger than configured max", code: connect.CodeResourceExhausted,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := New(t)
				leader := c.Init()
				n := c.newNode(2)
				relay := c.startRelay(t, leader, relaying{
					cert: nodeCertificate(t, leader),
					answer: func(call int, stream pbconnect.JoinServiceJoinAwaitServerStream) (bool, error) {
						if call > 1 {
							return false, nil
						}
						return true, tc.answer(c, n, stream)
					},
				})
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				progress, _ := c.join(ctx, n, relay)
				shown := c.pending(progress) // the reveal's answer confirms the record

				p := c.nextProgress(progress)
				if tc.says == "" {
					if p.State != pb.JoinState_JOIN_STATE_PENDING || p.Code != shown.Code || p.Err == nil {
						t.Fatalf("the joining node reports %v, code %q, %v; want the failure reported, still PENDING with code %s", p.State, p.Code, p.Err, shown.Code)
					}
					c.Advance(5 * time.Second) // past the joining node's pause
					if p := c.pending(progress); p.Code != shown.Code {
						t.Fatalf("the joining node shows code %s once it calls again, want %s", p.Code, shown.Code)
					}
					stop()
					c.Eventually(c.joinEnded(progress), "the join does not end with its context")
					return
				}
				if p.State != pb.JoinState_JOIN_STATE_UNSPECIFIED || p.Err == nil || !strings.Contains(p.Err.Error(), tc.says) || connect.CodeOf(p.Err) != tc.code {
					t.Fatalf("the joining node reports %v, %v; want the join ended, with %v saying %q", p.State, p.Err, tc.code, tc.says)
				}
				c.Eventually(c.joinEnded(progress), "the join does not end after its outcome")
				if _, err := nodefiles.LoadIdentity(n.dir); !errors.Is(err, nodefiles.ErrNoIdentity) {
					t.Errorf("the identity of the ended join = %v, want it removed (nodefiles.ErrNoIdentity)", err)
				}
			})
		})
	}
}

// joinService returns a JoinService client that calls the node at addr from
// the address from, trusting the cluster CA of n's store, as a joining node
// does once JoinStart has answered.
func (c *Cluster) joinService(t *testing.T, from string, n *Node, addr string) pbconnect.JoinServiceClient {
	t.Helper()
	caPEM, _ := n.Core.CACertificates()
	client, err := transport.PublicClient(c.net.dialer(from), caPEM, n.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	return pbconnect.NewJoinServiceClient(connect.NewClient(connecthttp.NewTransport(client, "https://"+addr)))
}

// awaitRequest returns the JoinAwait request of the node whose identity is
// id, with the proof of its certificate key, for the cluster of n, as
// join.proto describes it.
func awaitRequest(t *testing.T, id *nodefiles.Identity, n *Node) *pb.JoinAwaitRequest {
	t.Helper()
	caPEM, _ := n.Core.CACertificates()
	caFP, err := ca.Fingerprint(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	msg := append([]byte("homestead join-await v1\x00"), id.ID[:]...)
	sig, err := id.CertKey.Sign(nil, append(msg, caFP...), nil)
	if err != nil {
		t.Fatal(err)
	}
	return &pb.JoinAwaitRequest{JoinId: id.ID.String(), Signature: sig}
}

// waitingAwait makes a JoinAwait call with req, which must answer PENDING
// and wait on, and returns its stream, which is closed when the test ends.
func waitingAwait(t *testing.T, service pbconnect.JoinServiceClient, req *pb.JoinAwaitRequest) pbconnect.JoinServiceJoinAwaitClientStream {
	t.Helper()
	stream, err := service.JoinAwait(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := stream.Close(); err != nil {
			t.Error(err)
		}
	})
	if msg, err := stream.Receive(); err != nil || msg.GetState() != pb.JoinState_JOIN_STATE_PENDING {
		t.Fatalf("a JoinAwait call = %v, %v; want PENDING", msg.GetState(), err)
	}
	return stream
}

// The leader keeps at most two JoinAwait calls waiting at once for one node.
// A newer call, with a valid proof, takes the place of the oldest, which ends
// with Unavailable, and the joining node calls again: a node whose earlier
// calls the leader has not yet seen end, as on a flaky link, is never
// refused.
func TestJoinAwaitTakesThePlaceOfTheOldestOfTwoCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		n := c.newNode(2)
		progress, _ := c.join(t.Context(), n, leader.addr)
		identity, err := nodefiles.LoadIdentity(n.dir)
		if err != nil {
			t.Fatal(err)
		}
		shown := c.pending(progress)
		synctest.Wait() // the joining node's own call waits at the leader
		service := c.joinService(t, "outsider.test:7443", leader, leader.addr)
		req := awaitRequest(t, identity, leader)

		second := waitingAwait(t, service, req)
		waitingAwait(t, service, req) // the third, served
		p := c.nextProgress(progress)
		if p.State != pb.JoinState_JOIN_STATE_PENDING || p.Code != shown.Code || connect.CodeOf(p.Err) != connect.CodeUnavailable || !strings.Contains(p.Err.Error(), "took the place") {
			t.Fatalf("the joining node reports %v, code %q, %v; want the end of its own call, the oldest, reported as %v, still PENDING with code %s",
				p.State, p.Code, p.Err, connect.CodeUnavailable, shown.Code)
		}

		waitingAwait(t, service, req) // the fourth takes the place of the second, now the oldest
		if _, err := second.Receive(); connect.CodeOf(err) != connect.CodeUnavailable || !strings.Contains(err.Error(), "took the place") {
			t.Fatalf("the second call, once a fourth is served, = %v; want it ended with %v", err, connect.CodeUnavailable)
		}
	})
}

// A JoinAwait call whose proof does not prove the node's key is refused
// before it waits, so it cannot take the place of a call that does: only the
// holder of the node's key can.
func TestJoinAwaitWithAnInvalidProofDisplacesNoCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		n := c.newNode(2)
		progress, id := c.join(t.Context(), n, leader.addr)
		identity, err := nodefiles.LoadIdentity(n.dir)
		if err != nil {
			t.Fatal(err)
		}
		c.pending(progress)
		synctest.Wait() // the joining node's own call waits at the leader
		service := c.joinService(t, "outsider.test:7443", leader, leader.addr)
		waitingAwait(t, service, awaitRequest(t, identity, leader)) // two calls wait, the most for one node

		stranger, err := nodefiles.NewIdentity("stranger")
		if err != nil {
			t.Fatal(err)
		}
		forged := awaitRequest(t, stranger, leader)
		forged.JoinId = id.String()
		for range 2 {
			stream, err := service.JoinAwait(t.Context(), forged)
			if err != nil {
				t.Fatal(err)
			}
			if msg, err := stream.Receive(); connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatalf("a JoinAwait call with a proof by another key = %v, %v; want %v", msg.GetState(), err, connect.CodePermissionDenied)
			}
			if err := stream.Close(); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		select {
		case p := <-progress:
			t.Fatalf("the joining node reports %v, %v; want its call still waiting", p.State, p.Err)
		default:
		}
		if err := leader.Core.Joins().Approve(id, pb.Priority_PRIORITY_NORMAL); err != nil {
			t.Fatal(err)
		}
		c.approved(progress)
	})
}

// A leader that stops while a joining node waits on it ends the wait as one
// that calling again may mend (Unavailable), not as Canceled, which would end
// the join: the joining node calls again until the leader is back, and the
// join goes on.
func TestJoinWaitsOnWhenTheLeaderStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		n := c.newNode(2)
		progress, id := c.join(t.Context(), n, leader.addr)
		shown := c.pending(progress)
		synctest.Wait() // the joining node's call waits at the leader

		c.Stop(leader)
		if p := c.nextProgress(progress); p.State != pb.JoinState_JOIN_STATE_PENDING || p.Err == nil {
			t.Fatalf("the joining node reports %v, %v; want the end of its wait reported, still PENDING", p.State, p.Err)
		}
		c.Start(leader)
		c.Advance(probation + oneRound) // the restarted leader serves its probation, then leads
		for {
			p := c.nextProgress(progress)
			if p.State != pb.JoinState_JOIN_STATE_PENDING || p.Code != shown.Code {
				t.Fatalf("the joining node reports %v, code %q, %v; want it still PENDING with code %s", p.State, p.Code, p.Err, shown.Code)
			}
			if p.Err == nil {
				break // it waits at the leader again
			}
			c.Advance(5 * time.Second) // past the joining node's pause
		}
		if err := leader.Core.Joins().Approve(id, pb.Priority_PRIORITY_NORMAL); err != nil {
			t.Fatal(err)
		}
		c.approved(progress)
	})
}

// An approved leader-eligible node starts with a store that holds every node
// record of the cluster, before its first merge. The leader's housekeeping
// then writes its wrap, and it opens the cluster's secrets.
func TestRankedJoinerStartsWithSeededStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		c.AddMember(pb.Priority_PRIORITY_AVOID, 3)
		n := c.newNode(2)
		progress, id := c.join(t.Context(), n, leader.addr)
		c.pending(progress)
		if err := leader.Core.Joins().Approve(id, pb.Priority_PRIORITY_NORMAL); err != nil {
			t.Fatal(err)
		}
		c.approved(progress)

		want, err := leader.Core.Store().List(store.KindNode)
		if err != nil {
			t.Fatal(err)
		}
		s, err := store.Open(nodefiles.StorePath(n.dir))
		if err != nil {
			t.Fatalf("the approved node has no store: %v", err)
		}
		got, err := s.List(store.KindNode)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("the approved node's store holds node records %v, want the leader's %v", got, want)
		}

		c.Start(n)
		dk, err := leader.Core.Keyring().Current(leader.Core.Store())
		if err != nil {
			t.Fatal(err)
		}
		c.Eventually(holds(t, n, store.Key{Kind: store.KindKeyWrap, ID: records.KeyWrapID(dk.ID, id)}), "the new member's wrap does not reach it")
		if got, want := opened(t, n, secrets.SecretCAKey), opened(t, leader, secrets.SecretCAKey); got != want {
			t.Fatalf("the new member opens %s to a value other than the leader's", secrets.SecretCAKey)
		}
	})
}

// A worker holds no store (spec §13): an approved NEVER node is given none,
// and saves the member list the approval carries as members.json, with the
// address of the member it joined through, so that it can reach the cluster
// again before it hears from any member.
func TestWorkerJoinerGetsNoStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		n := c.newNode(4)
		progress, id := c.join(t.Context(), n, leader.addr)
		c.pending(progress)
		if err := leader.Core.Joins().Approve(id, pb.Priority_PRIORITY_NEVER); err != nil {
			t.Fatal(err)
		}
		c.approved(progress)
		if _, err := nodefiles.LoadCerts(n.dir); err != nil {
			t.Fatalf("the approved worker saved no certificates: %v", err)
		}
		holdsNoStore(t, n)
		savedPriority(t, n, pb.Priority_PRIORITY_NEVER)
		members, err := nodefiles.LoadMembers(n.dir)
		if err != nil {
			t.Fatalf("the approved worker saved no member list: %v", err)
		}
		want := map[uuid.UUID]pb.Priority{leader.Core.ID(): pb.Priority_PRIORITY_NORMAL, id: pb.Priority_PRIORITY_NEVER}
		if len(members) != len(want) {
			t.Fatalf("the worker's members.json holds %d members, want %d", len(members), len(want))
		}
		names := map[uuid.UUID]string{leader.Core.ID(): leader.Name, id: n.Name}
		for _, m := range members {
			if p, ok := want[m.ID]; !ok || m.State != pb.NodeState_NODE_STATE_APPROVED || m.Priority != p {
				t.Errorf("the worker's members.json holds %s, %v at %v; want the leader and the worker, APPROVED, each at its priority", m.ID, m.State, m.Priority)
			}
			if m.Name != names[m.ID] {
				t.Errorf("the worker's members.json names %s %q, want %q", m.ID, m.Name, names[m.ID])
			}
		}
		peers, err := nodefiles.LoadPeers(n.dir)
		if want := []nodefiles.Peer{{ID: leader.Core.ID(), Addr: leader.addr}}; err != nil || !reflect.DeepEqual(peers, want) {
			t.Errorf("the worker's peers.json holds %v, %v; want the leader at the address it joined through, %v", peers, err, want)
		}
	})
}

// A worker that joins through a member that does not lead records that
// member's address, the one it reached, and no other.
func TestWorkerJoinedThroughAMemberRecordsItsAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, member), "the first node does not lead")

		n := c.newNode(4)
		progress, id := c.join(t.Context(), n, member.addr)
		c.pending(progress)
		if err := leader.Core.Joins().Approve(id, pb.Priority_PRIORITY_NEVER); err != nil {
			t.Fatal(err)
		}
		if p := c.approved(progress); p.Via != member.Core.ID() {
			t.Errorf("APPROVED came through node %s, by the join's report, want the member the join called, %s", p.Via, member.Core.ID())
		}
		members, err := nodefiles.LoadMembers(n.dir)
		if err != nil {
			t.Fatal(err)
		}
		peers, err := nodefiles.LoadPeers(n.dir)
		if want := []nodefiles.Peer{{ID: member.Core.ID(), Addr: member.addr}}; err != nil || !reflect.DeepEqual(peers, want) {
			t.Errorf("the worker's peers.json holds %v, %v; want the member it joined through, %v", peers, err, want)
		}
		if len(members) != 3 {
			t.Errorf("the worker's members.json holds %d members, want 3", len(members))
		}
	})
}

// savedPriority fails the test unless n's node.json holds the priority want.
func savedPriority(t *testing.T, n *Node, want pb.Priority) {
	t.Helper()
	if l, err := nodefiles.LoadLocal(n.dir); err != nil || l.Priority != want {
		t.Errorf("%s's node.json holds the priority %v (%v), want %v", n.Name, l.Priority, err, want)
	}
}

// A removed node is refused both ways (spec §17 [6]): a member that calls it
// refuses it as removed (ca.ErrRemoved), and its own heartbeat is refused,
// which stops it (daemon.ErrNodeRemoved).
func TestRemovedNodeRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		removed := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, removed), "the first node does not lead")
		// Cut off, the removed node learns of its removal only once the link
		// is back, and serves meanwhile.
		c.Cut(leader, removed)
		updateNode(t, leader, removed, func(rec *pb.NodeRecord) { rec.State = pb.NodeState_NODE_STATE_REMOVED })

		// The leader's call, from an address the cut does not reach.
		const callerAddr = "caller.test:7443"
		peers := c.peerService(t, callerAddr, nodeCertificate(t, leader), leader, removed.addr)
		ctx := transport.WithPeer(t.Context(), removed.Core.ID())
		if _, err := peers.Heartbeat(ctx, &pb.HeartbeatRequest{}); !errors.Is(err, ca.ErrRemoved) {
			t.Errorf("a heartbeat call to the removed node = %v, want ca.ErrRemoved", err)
		}

		c.Heal(leader, removed)
		c.Advance(twoRounds)
		if err := c.stoppedOnItsOwn(removed); !errors.Is(err, daemon.ErrNodeRemoved) {
			t.Fatalf("the removed node stopped with %v, want daemon.ErrNodeRemoved", err)
		}
	})
}

// A certificate that the cluster CA signed for an approved member's UUID,
// but for a key pair other than the member's, is refused (spec §17 [19]).
func TestForgedCertWithMemberUUIDRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, member), "the first node does not lead")

		der, err := leader.Core.Keyring().OpenSecret(leader.Core.Store(), secrets.SecretCAKey)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := x509.ParsePKCS8PrivateKey(der)
		if err != nil {
			t.Fatal(err)
		}
		caKey, ok := parsed.(*mldsa.PrivateKey)
		if !ok {
			t.Fatalf("the CA key is a %T", parsed)
		}
		forgedKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		caPEM, _ := leader.Core.CACertificates()
		forged, err := ca.SignNode(caPEM, caKey, forgedKey.PublicKey(), member.Core.ID(), member.Name, leader.clock.Now())
		if err != nil {
			t.Fatal(err)
		}

		cert := &tls.Certificate{Certificate: [][]byte{certDER(t, forged)}, PrivateKey: forgedKey}
		peers := c.peerService(t, "forger.test:7443", cert, member, leader.addr)
		ctx := transport.WithPeer(t.Context(), leader.Core.ID())
		if _, err := peers.Heartbeat(ctx, &pb.HeartbeatRequest{}); !errors.Is(err, transport.ErrKeyMismatch) {
			t.Fatalf("a heartbeat with the forged certificate = %v, want the leader's refusal, transport.ErrKeyMismatch", err)
		}
	})
}

// The message with which a node reports that its own record is missing.
const ownRecordMissing = "this node's own node record is missing from its store"

// A node whose own record is missing from its store, as when a deletion of it
// reaches the node from a peer, runs on outside the cluster: it logs that
// once, at Error, neither replicates nor leads, and starts again.
func TestNodeWhoseRecordIsMissingKeepsRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		b := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, b), "the first node does not lead")
		c.Eventually(c.storesEqual(leader, b), "the new member's store does not match the leader's")

		// The leader's write path deletes no APPROVED record, so the
		// deletion is applied as replication applies a peer's records.
		own := nodeKey(b.Core.ID())
		stored := held(t, b, own)
		marker := store.Record{Key: own, Deleted: true, Stamp: hlc.Stamp{Wall: stored.Stamp.Wall + 1, Node: leader.Core.ID()}}
		latest, err := b.Core.Store().Latest()
		if err != nil {
			t.Fatal(err)
		}
		if err := b.Core.Store().ApplyBatch(hlc.New(b.Core.ID(), b.clock, latest), []store.Record{marker}); err != nil {
			t.Fatal(err)
		}
		c.Eventually(b.Core.OwnRecordMissing, "the node does not report its own record missing")

		c.Advance(twoRounds)
		writeSecret(t, leader, "system/after", "v")
		c.Advance(twoRounds)
		if _, ok, err := b.Core.Store().Get(secretKey("system/after")); err != nil || ok {
			t.Errorf("the node without its own record took in the leader's later write: %v, %v; want it not to replicate", ok, err)
		}
		if b.Core.IsLeader() {
			t.Error("the node without its own record leads")
		}
		if lines := b.logged(slog.LevelError, ownRecordMissing); len(lines) != 1 {
			t.Errorf("the node logged %q at Error, want one line", lines)
		}

		c.Stop(b) // fails the test if the node stopped with an error
		c.Start(b)
		c.Advance(oneRound)
		if lines := b.logged(slog.LevelError, ownRecordMissing); len(lines) != 2 {
			t.Errorf("the node, started again, logged %q at Error, want one more line", lines)
		}
	})
}

// A connection that is not a node's reaches only the public services: a
// node-only call over it is not served.
func TestNodeOnlyCallsAreRefusedOnAPublicConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		client := transport.BootstrapClient(c.net.dialer("outsider.test:7443"))
		t.Cleanup(client.CloseIdleConnections)
		peers := pbconnect.NewPeerServiceClient(connect.NewClient(connecthttp.NewTransport(client, "https://"+leader.addr)))
		if _, err := peers.Merge(t.Context(), &pb.MergeRequest{}); connect.CodeOf(err) != connect.CodeUnimplemented {
			t.Fatalf("Merge over a public connection = %v, want it not served (%v)", err, connect.CodeUnimplemented)
		}
	})
}

// Found on three Raspberry Pis: a node that joins through a member other than
// the leader knows only that member's address, and only ever calls out. Its
// peers learn its address from its heartbeats; without that, none could merge
// with it, so none could lead. Its discovery, as every node's here, finds
// nothing: it learns every other member's address from heartbeats, and
// connects to each.
func TestNodeJoinedThroughAMemberLeavesTheClusterALeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		first := c.Init()
		second := c.AddMember(pb.Priority_PRIORITY_NORMAL, 2)
		c.Advance(oneRound)
		c.Eventually(leads(first, first, second), "the first node does not lead")

		third := c.newNode(2)
		progress, id := c.join(t.Context(), third, second.addr)
		c.pending(progress)
		if err := first.Core.Joins().Approve(id, pb.Priority_PRIORITY_NORMAL); err != nil {
			t.Fatal(err)
		}
		c.approved(progress)
		c.Start(third)

		all := []*Node{first, second, third}
		c.Advance(probation + oneRound)
		for _, m := range []*Node{first, second} {
			c.Eventually(func() bool { return knowsAt(third, m) && hears(third, m) && hears(m, third) },
				"the node joined through "+second.Name+" does not know "+m.Name+"'s address, or the two do not hear each other")
		}
		leader := c.leader()
		c.Eventually(leads(leader, all...), "the three nodes do not agree on a leader")
		writeSetting(t, leader, records.SettingProbationSeconds, "30")
		c.Eventually(c.storesEqual(all...), "a write on the leader does not reach every node")
	})
}
