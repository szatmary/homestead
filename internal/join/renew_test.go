package join_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodetest"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
	"github.com/szatmary/homestead/internal/transport"
)

// Reissue issues an approved member certificates naming the hostname it
// asks for, after writing that hostname to its record.
func TestReissueWritesTheHostnameItNames(t *testing.T) {
	core, _ := newLeader(t)
	id := recordNode(t, core, uuid.New(), pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
	certs, err := core.Joins().Reissue(id.ID, "renamed")
	if err != nil {
		t.Fatal(err)
	}
	for which, certPEM := range map[string][]byte{"node": certs.Node, "web": certs.Web} {
		if names, err := ca.NamesHostname(certPEM, "renamed"); err != nil || !names {
			t.Errorf("the %s certificate does not name the hostname asked for: %v", which, err)
		}
	}
	caPEM, webCAPEM := core.CACertificates()
	if !bytes.Equal(certs.CA, caPEM) || !bytes.Equal(certs.WebCA, webCAPEM) {
		t.Error("Reissue does not return the cluster's CA certificates")
	}
	if rec, _, err := records.Node(core.Store(), id.ID); err != nil || rec.GetHostname() != "renamed" {
		t.Fatalf("the record names the hostname %q (%v), want %q", rec.GetHostname(), err, "renamed")
	}
}

// Reissue refuses a hostname that is not one DNS label, and a node that is
// not an approved member, and writes nothing.
func TestReissueRefuses(t *testing.T) {
	core, _ := newLeader(t)
	approved := recordNode(t, core, uuid.New(), pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
	pending := recordNode(t, core, uuid.New(), pb.NodeState_NODE_STATE_PENDING, pb.Priority_PRIORITY_NORMAL)
	removed := recordNode(t, core, uuid.New(), pb.NodeState_NODE_STATE_REMOVED, pb.Priority_PRIORITY_NORMAL)
	for _, tc := range []struct {
		name     string
		id       uuid.UUID
		hostname string
		code     connect.Code
		says     string
	}{
		{"a hostname of two labels", approved.ID, "two.labels", connect.CodeInvalidArgument, "hostname"},
		{"no hostname", approved.ID, "", connect.CodeInvalidArgument, "hostname"},
		{"a PENDING node", pending.ID, "node", connect.CodeFailedPrecondition, "no APPROVED record"},
		{"a REMOVED node", removed.ID, "node", connect.CodeFailedPrecondition, "no APPROVED record"},
		{"an unknown node", uuid.New(), "node", connect.CodeFailedPrecondition, "no APPROVED record"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := storeDigest(t, core)
			_, err := core.Joins().Reissue(tc.id, tc.hostname)
			wantCode(t, err, tc.code, tc.says)
			if !reflect.DeepEqual(before, storeDigest(t, core)) {
				t.Error("a refused Reissue changed the store")
			}
		})
	}
}

// renewing is a leader, serving RenewCert as its port does, and a node that
// renews through it.
type renewing struct {
	core  *daemon.Core // the leader
	nodes *nodetest.Cluster
	// leader is the leader's node identity on its node connections, and
	// leaderAddr its port.
	leader     *nodetest.Node
	leaderAddr string
	// asker is the node that renews, as its connections show it, and
	// recorded its keys and UUID, as the leader's store records them.
	asker    *nodetest.Node
	recorded *nodefiles.Identity
}

func newRenewing(t *testing.T) *renewing {
	t.Helper()
	core, _ := newLeader(t)
	nodes := nodetest.New(t)
	r := &renewing{core: core, nodes: nodes, leader: nodes.AddNode(t), asker: nodes.AddNode(t)}
	r.leaderAddr = servePeer(t, r.leader, peers{joins: core.Joins()})
	r.recorded = recordNode(t, core, r.asker.ID, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
	return r
}

// follower serves, as a new node of the cluster, the RenewCert of a member
// that does not lead, and knows of the leader at addr if known, and returns
// the node and its address.
func (r *renewing) follower(t *testing.T, leader uuid.UUID, addr string, known bool) membership.PeerAddr {
	t.Helper()
	n := r.nodes.AddNode(t)
	served := servePeer(t, n, peers{joins: join.NewServer(notLeading{Core: r.core, leader: leader, addr: addr, known: known}, slog.New(slog.DiscardHandler))})
	return membership.PeerAddr{ID: n.ID, Addr: served}
}

// renewal is the asker's renewal, naming hostname, asking peers, and
// recording its calls in calls.
func (r *renewing) renewal(t *testing.T, hostname string, calls *calls, peers ...membership.PeerAddr) join.Renewal {
	caPEM, webCAPEM := r.core.CACertificates()
	return join.Renewal{
		ID:       r.asker.ID,
		WebKey:   &r.recorded.WebKey.PublicKey,
		Hostname: hostname,
		CAPEM:    caPEM,
		WebCAPEM: webCAPEM,
		Members:  storeLookup(t, r.core),
		Now:      r.core.Clock().Now,
		Peers:    peers,
		Client:   calls.client(t, r.asker),
	}
}

// A member that does not lead refuses RenewCert, naming the leader, and
// Renew asks the leader next, which renews the node for the hostname it
// names.
func TestRenewAsksTheLeaderThatARefusalNames(t *testing.T) {
	r := newRenewing(t)
	follower := r.follower(t, r.leader.ID, r.leaderAddr, true)
	var called calls
	certs, err := join.Renew(t.Context(), r.renewal(t, "asker", &called, follower))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{follower.Addr, r.leaderAddr}; !reflect.DeepEqual(called.called(), want) {
		t.Errorf("Renew called %v, want %v", called.called(), want)
	}
	caPEM, webCAPEM := r.core.CACertificates()
	if !bytes.Equal(certs.CA, caPEM) || !bytes.Equal(certs.WebCA, webCAPEM) {
		t.Error("Renew does not return the CA certificates it was given")
	}
	if names, err := ca.NamesHostname(certs.Node, "asker"); err != nil || !names {
		t.Errorf("the renewed node certificate does not name the hostname: %v", err)
	}

	_, err = peerClient(t, r.asker, follower.Addr).RenewCert(transport.WithPeer(t.Context(), follower.ID), &pb.RenewCertRequest{Hostname: "asker"})
	if nl, ok := join.AsNotLeader(err); !ok || nl.Leader != r.leader.ID || nl.Addr != r.leaderAddr {
		t.Fatalf("RenewCert on a member that does not lead = %v; want a refusal naming the leader", err)
	}
}

// A member that knows of no leader says so, and Renew has no one to ask
// next.
func TestRenewCertOnAMemberThatKnowsOfNoLeader(t *testing.T) {
	r := newRenewing(t)
	follower := r.follower(t, uuid.Nil, "", false)
	_, err := peerClient(t, r.asker, follower.Addr).RenewCert(transport.WithPeer(t.Context(), follower.ID), &pb.RenewCertRequest{Hostname: "asker"})
	if nl, ok := join.AsNotLeader(err); !ok || nl.Leader != uuid.Nil {
		t.Fatalf("RenewCert on a member that knows of no leader = %v; want a refusal naming none", err)
	}
	var called calls
	_, err = join.Renew(t.Context(), r.renewal(t, "asker", &called, follower))
	if err == nil || !strings.Contains(err.Error(), "knows of no leader") {
		t.Fatalf("Renew = %v, want an error carrying the refusal", err)
	}
}

// Renew asks each node once: two members that name each other as the leader
// do not keep it asking.
func TestRenewAsksEachNodeOnce(t *testing.T) {
	r := newRenewing(t)
	first := r.nodes.AddNode(t)
	second := r.nodes.AddNode(t)
	// Each names the other, at an address known only once both serve.
	firstDeps := &notLeading{Core: r.core, leader: second.ID, known: true}
	secondDeps := &notLeading{Core: r.core, leader: first.ID, known: true}
	firstAddr := servePeer(t, first, peers{joins: join.NewServer(firstDeps, slog.New(slog.DiscardHandler))})
	secondAddr := servePeer(t, second, peers{joins: join.NewServer(secondDeps, slog.New(slog.DiscardHandler))})
	firstDeps.addr, secondDeps.addr = secondAddr, firstAddr

	var called calls
	_, err := join.Renew(t.Context(), r.renewal(t, "asker", &called, membership.PeerAddr{ID: first.ID, Addr: firstAddr}))
	if err == nil || !strings.Contains(err.Error(), "no member renewed") {
		t.Fatalf("Renew = %v, want an error saying no member renewed", err)
	}
	if want := []string{firstAddr, secondAddr}; !reflect.DeepEqual(called.called(), want) {
		t.Errorf("Renew called %v, want each node once: %v", called.called(), want)
	}
}

// A refusal of the node as removed ends Renew at once.
func TestRenewStopsWhenTheNodeIsRemoved(t *testing.T) {
	r := newRenewing(t)
	r.nodes.Remove(r.asker)
	follower := r.follower(t, r.leader.ID, r.leaderAddr, true)
	var called calls
	_, err := join.Renew(t.Context(), r.renewal(t, "asker", &called, membership.PeerAddr{ID: r.leader.ID, Addr: r.leaderAddr}, follower))
	if !errors.Is(err, transport.ErrRemoved) {
		t.Fatalf("Renew = %v, want transport.ErrRemoved", err)
	}
	if want := []string{r.leaderAddr}; !reflect.DeepEqual(called.called(), want) {
		t.Errorf("Renew called %v, want %v alone", called.called(), want)
	}
}

// RenewCert refuses a node of a UUID that is not a member's. The peer checks
// refuse one the member list does not know, as RequireNode does on every
// call; and one that passed them, but of which the leader's store holds no
// record, RenewCert refuses as not an approved member. Neither writes.
func TestRenewCertRefusesAnUnknownNode(t *testing.T) {
	r := newRenewing(t)
	unlisted := r.nodes.AddNode(t)
	r.nodes.Forget(unlisted)
	unrecorded := r.nodes.AddNode(t) // the peer checks know it; the leader's store does not
	before := storeDigest(t, r.core)

	toLeader := transport.WithPeer(t.Context(), r.leader.ID)
	_, err := peerClient(t, unlisted, r.leaderAddr).RenewCert(toLeader, &pb.RenewCertRequest{Hostname: "unlisted"})
	if !errors.Is(err, transport.ErrNotMember) {
		t.Errorf("RenewCert from a node the member list does not know = %v, want transport.ErrNotMember", err)
	}
	_, err = peerClient(t, unrecorded, r.leaderAddr).RenewCert(toLeader, &pb.RenewCertRequest{Hostname: "unrecorded"})
	wantCode(t, err, connect.CodeFailedPrecondition, "no APPROVED record")
	if !reflect.DeepEqual(before, storeDigest(t, r.core)) {
		t.Error("a refused RenewCert changed the store")
	}
}

// storeDigest returns the digest of core's store.
func storeDigest(t *testing.T, core *daemon.Core) []store.DigestEntry {
	t.Helper()
	d, err := core.Store().Digest()
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// With no member to ask, Renew says so.
func TestRenewWithNoMemberToAsk(t *testing.T) {
	r := newRenewing(t)
	var called calls
	if _, err := join.Renew(t.Context(), r.renewal(t, "asker", &called)); err == nil || !strings.Contains(err.Error(), "no member to ask") {
		t.Fatalf("Renew = %v, want an error saying it has no member to ask", err)
	}
}

// Renew refuses certificates that do not name the hostname it asked for.
func TestRenewRefusesCertificatesForAnotherHostname(t *testing.T) {
	r := newRenewing(t)
	elsewhere := r.nodes.AddNode(t)
	addr := servePeer(t, elsewhere, otherHostname{core: r.core, id: r.asker.ID})
	var called calls
	_, err := join.Renew(t.Context(), r.renewal(t, "asker", &called, membership.PeerAddr{ID: elsewhere.ID, Addr: addr}))
	if err == nil || !strings.Contains(err.Error(), "does not name this node's hostname") {
		t.Fatalf("Renew = %v, want a refusal of certificates for another hostname", err)
	}
}

// otherHostname is a leader that renews node id's certificates for the
// hostname "elsewhere", whatever the call asks.
type otherHostname struct {
	pbconnect.UnimplementedPeerServiceHandler
	core *daemon.Core
	id   uuid.UUID
}

func (o otherHostname) RenewCert(context.Context, *pb.RenewCertRequest) (*pb.RenewCertResponse, error) {
	certs, err := o.core.Joins().Reissue(o.id, "elsewhere")
	if err != nil {
		return nil, err
	}
	return &pb.RenewCertResponse{NodeCertPem: certs.Node, WebCertPem: certs.Web}, nil
}
