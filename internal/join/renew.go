package join

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/transport"
)

// Certificate renewal (spec §9). Every member renews its node and web
// certificates together: the leader with Reissue, and any other node with
// Renew, which calls RenewCert on the leader. RenewCert is never relayed: the
// caller's identity, which the peer checks take from its certificate, is
// what it asks about, and no call lets a node say who a caller is.

// RenewCert issues the calling node new certificates: see peer.proto. Only
// the leader answers; any other node refuses with notLeader. It must be
// served behind transport.RequireNode, with expiry excused, so that a node
// whose certificate expired while it was off can renew.
func (s *Server) RenewCert(ctx context.Context, req *pb.RenewCertRequest) (*pb.RenewCertResponse, error) {
	caller, ok := transport.NodeFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeInternal, "join: RenewCert names no calling node: it must be served behind transport.RequireNode")
	}
	if !s.d.IsLeader() {
		return nil, s.notLeader()
	}
	certs, err := s.Reissue(caller, req.GetHostname())
	if err != nil {
		return nil, err
	}
	return &pb.RenewCertResponse{NodeCertPem: certs.Node, WebCertPem: certs.Web}, nil
}

// Reissue issues node id, an approved member, new node and web certificates
// naming hostname (Deps.IssueCerts), and returns them with both CA
// certificates. If hostname is not the one id's node record holds, it first
// writes it to the record, through the write path and so records.Check.
// Only the leader reissues: it is RenewCert's work for its caller, and the
// leader's own renewal. Its errors are a call's: InvalidArgument for a
// hostname that is not one DNS label, FailedPrecondition for a node that is
// not an approved member, and leaderError's otherwise.
func (s *Server) Reissue(id uuid.UUID, hostname string) (nodefiles.Certs, error) {
	if err := ca.CheckLabel(hostname); err != nil {
		return nodefiles.Certs{}, invalid("renew the certificates of node %s: hostname: %v", id, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok, err := records.Node(s.d.Store(), id)
	if err != nil {
		return nodefiles.Certs{}, storeError(err)
	}
	if !ok || rec.GetState() != pb.NodeState_NODE_STATE_APPROVED {
		return nodefiles.Certs{}, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf(
			"join: renew the certificates of node %s: the leader's store holds no APPROVED record of it", id))
	}
	if rec.GetHostname() != hostname {
		rec.Hostname = hostname
		if err := s.writeNode(rec); err != nil {
			return nodefiles.Certs{}, s.leaderError("RenewCert", err)
		}
	}
	certs, err := s.d.IssueCerts(id, hostname)
	if err != nil {
		return nodefiles.Certs{}, s.leaderError("RenewCert", err)
	}
	return certs, nil
}

// notLeader returns RenewCert's refusal by a node that does not lead:
// FailedPrecondition, with a NotLeader detail naming the leader this node
// knows of, and its address, or neither.
func (s *Server) notLeader() *connect.Error {
	leader, addr, ok := s.d.LeaderAddr()
	detail := &pb.NotLeader{}
	msg := "join: RenewCert: this node does not lead, and knows of no leader: call again later"
	if ok {
		detail.LeaderId, detail.LeaderAddr = leader.String(), addr
		msg = fmt.Sprintf("join: RenewCert: this node does not lead: node %s leads, at the address %q", leader, addr)
	}
	d, err := connectproto.NewErrorDetail(detail)
	if err != nil {
		return connect.NewError(connect.CodeInternal, "join: RenewCert: encode the NotLeader detail: "+err.Error()).WithCause(err)
	}
	return connect.NewError(connect.CodeFailedPrecondition, msg).WithDetail(d)
}

// NotLeaderError is RenewCert's refusal by a node that does not lead, as
// AsNotLeader finds it in a call's error.
type NotLeaderError struct {
	Leader uuid.UUID // the leader the refusing node knows of; uuid.Nil if none
	Addr   string    // its address; empty if the node knows of no leader, or not its address
}

func (e *NotLeaderError) Error() string {
	if e.Leader == uuid.Nil {
		return "join: the node does not lead, and knows of no leader"
	}
	return fmt.Sprintf("join: the node does not lead: node %s leads, at the address %q", e.Leader, e.Addr)
}

// AsNotLeader returns the refusal that err, a RenewCert call's error, carries
// if the node called does not lead: the server's FailedPrecondition with a
// NotLeader detail. A detail that does not parse is no refusal of this kind.
func AsNotLeader(err error) (*NotLeaderError, bool) {
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok || !ce.IsRemote() || ce.Code() != connect.CodeFailedPrecondition {
		return nil, false
	}
	for _, d := range ce.Details() {
		msg, err := connectproto.UnmarshalErrorDetail(d)
		if err != nil {
			continue
		}
		nl, ok := msg.(*pb.NotLeader)
		if !ok {
			continue
		}
		if nl.GetLeaderId() == "" {
			return &NotLeaderError{}, true
		}
		leader, err := uuid.Parse(nl.GetLeaderId())
		if err != nil || leader == uuid.Nil {
			return nil, false
		}
		return &NotLeaderError{Leader: leader, Addr: nl.GetLeaderAddr()}, true
	}
	return nil, false
}

// Renewal is what Renew needs of the node whose certificates it renews.
type Renewal struct {
	ID       uuid.UUID
	WebKey   *ecdsa.PublicKey // the node's web key, for which the web certificate must be
	Hostname string           // the hostname the certificates must name, one DNS label
	// CAPEM and WebCAPEM are the cluster CA and web CA certificates, as the
	// node holds them.
	CAPEM, WebCAPEM []byte
	// Members is the node's member view, which the node certificate's peer
	// checks consult.
	Members ca.MemberLookup
	Now     func() time.Time
	// Peers are the members Renew asks, in turn, until one renews: the
	// leader first, if the node knows it. A member that does not lead names
	// the leader it knows of, if any, and Renew asks that node next.
	Peers []membership.PeerAddr
	// Client returns the PeerService client of the member at addr, over the
	// node's node client.
	Client func(addr string) pbconnect.PeerServiceClient
}

// Renew asks the leader for the node's new certificates, with RenewCert,
// and returns them, checked as issuedTo checks them, and naming the
// hostname, with both CA certificates. It asks r.Peers in turn, and the
// leader that any of them names, each node once, until one renews. A node
// whose certificate has expired cannot heartbeat, so a refusal that names
// the leader is how it learns which node leads.
//
// A peer that refuses the node as removed ends Renew at once with an error
// that satisfies errors.Is(err, transport.ErrRemoved). Otherwise the error
// joins each peer's.
func Renew(ctx context.Context, r Renewal) (nodefiles.Certs, error) {
	webCA, err := ca.ParseCACert(r.WebCAPEM)
	if err != nil {
		return nodefiles.Certs{}, fmt.Errorf("join: renew: %w", err)
	}
	to := issuedTo{id: r.ID, webKey: r.WebKey, caPEM: r.CAPEM, webCA: webCA, members: r.Members, now: r.Now}
	asked := map[uuid.UUID]bool{}
	queue := append([]membership.PeerAddr(nil), r.Peers...)
	var errs []error
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if asked[p.ID] {
			continue
		}
		asked[p.ID] = true
		resp, err := r.Client(p.Addr).RenewCert(transport.WithPeer(ctx, p.ID), &pb.RenewCertRequest{Hostname: r.Hostname})
		switch {
		case err == nil:
			if err := checkRenewed(to, r.Hostname, resp); err != nil {
				return nodefiles.Certs{}, err
			}
			return nodefiles.Certs{Node: resp.GetNodeCertPem(), Web: resp.GetWebCertPem(), CA: r.CAPEM, WebCA: r.WebCAPEM}, nil
		case errors.Is(err, transport.ErrRemoved), ctx.Err() != nil:
			return nodefiles.Certs{}, fmt.Errorf("join: renew at node %s: %w", p.ID, err)
		}
		if nl, ok := AsNotLeader(err); ok && nl.Leader != uuid.Nil && nl.Addr != "" {
			queue = append([]membership.PeerAddr{{ID: nl.Leader, Addr: nl.Addr}}, queue...)
		}
		errs = append(errs, fmt.Errorf("node %s at %s: %w", p.ID, p.Addr, err))
	}
	if len(errs) == 0 {
		return nodefiles.Certs{}, errors.New("join: renew: this node knows the address of no member to ask")
	}
	return nodefiles.Certs{}, fmt.Errorf("join: renew: no member renewed this node's certificates: %w", errors.Join(errs...))
}

// checkRenewed checks the certificates RenewCert returned, as to checks them,
// and that both name hostname.
func checkRenewed(to issuedTo, hostname string, resp *pb.RenewCertResponse) error {
	if err := to.check("RenewCert returned", resp.GetNodeCertPem(), resp.GetWebCertPem()); err != nil {
		return err
	}
	for which, certPEM := range map[string][]byte{"node": resp.GetNodeCertPem(), "web": resp.GetWebCertPem()} {
		names, err := ca.NamesHostname(certPEM, hostname)
		if err != nil {
			return fmt.Errorf("join: the %s certificate RenewCert returned: %w", which, err)
		}
		if !names {
			return fmt.Errorf("join: the %s certificate RenewCert returned does not name this node's hostname, %q", which, hostname)
		}
	}
	return nil
}
