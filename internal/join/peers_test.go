package join_test

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodetest"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/records/recordstest"
)

// The node calls of join.Server, RenewCert, Members, SecretValue, Leave,
// MoveClusterFoldersOff and IssueSetupCode, are served here as on a node's
// port: over real node connections, behind transport.RequireNode (nodetest).
// The connections' certificates come from nodetest's cluster CA, and its member
// list decides who passes the peer checks; the leader's store, a daemon.Core's,
// decides the rest.

// peers is PeerService with join.Server's calls, and no other.
type peers struct {
	pbconnect.UnimplementedPeerServiceHandler
	joins *join.Server
}

func (p peers) RenewCert(ctx context.Context, req *pb.RenewCertRequest) (*pb.RenewCertResponse, error) {
	return p.joins.RenewCert(ctx, req)
}

func (p peers) Members(ctx context.Context, req *pb.MembersRequest, stream pbconnect.PeerServiceMembersServerStream) error {
	return p.joins.Members(ctx, req, stream)
}

func (p peers) SecretValue(ctx context.Context, req *pb.SecretValueRequest) (*pb.SecretValueResponse, error) {
	return p.joins.SecretValue(ctx, req)
}

func (p peers) Leave(ctx context.Context, req *pb.LeaveRequest) (*pb.LeaveResponse, error) {
	return p.joins.Leave(ctx, req)
}

func (p peers) MoveClusterFoldersOff(ctx context.Context, req *pb.MoveClusterFoldersOffRequest) (*pb.MoveClusterFoldersOffResponse, error) {
	return p.joins.MoveClusterFoldersOff(ctx, req)
}

func (p peers) IssueSetupCode(ctx context.Context, req *pb.IssueSetupCodeRequest) (*pb.IssueSetupCodeResponse, error) {
	return p.joins.IssueSetupCode(ctx, req)
}

// servePeer serves h as n's port until the test ends, and returns its
// address.
func servePeer(t *testing.T, n *nodetest.Node, h pbconnect.PeerServiceHandler) string {
	t.Helper()
	rpc := connect.NewServer()
	pbconnect.RegisterPeerServiceHandler(rpc, h)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	return n.Serve(t, mux)
}

// calls is the addresses a node called, in order.
type calls struct {
	mu    sync.Mutex
	addrs []string
}

func (c *calls) called() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.addrs...)
}

// client returns a function that gives n's PeerService client of the node at
// an address, as join.Renewal.Client does, and records each address in c.
func (c *calls) client(t *testing.T, n *nodetest.Node) func(addr string) pbconnect.PeerServiceClient {
	return func(addr string) pbconnect.PeerServiceClient {
		c.mu.Lock()
		c.addrs = append(c.addrs, addr)
		c.mu.Unlock()
		return peerClient(t, n, addr)
	}
}

// peerClient returns n's PeerService client of the node at addr.
func peerClient(t *testing.T, n *nodetest.Node, addr string) pbconnect.PeerServiceClient {
	client := n.Client()
	t.Cleanup(client.CloseIdleConnections)
	return pbconnect.NewPeerServiceClient(connect.NewClient(connecthttp.NewTransport(client, "https://"+addr)))
}

// notLeading is the Deps of a member that does not lead: core's, but for
// leader choice, which names leader at addr, or no leader unless known.
type notLeading struct {
	*daemon.Core
	leader uuid.UUID
	addr   string
	known  bool
}

func (d notLeading) IsLeader() bool { return false }

func (d notLeading) LeaderAddr() (uuid.UUID, string, bool) {
	if !d.known {
		return uuid.Nil, "", false
	}
	return d.leader, d.addr, true
}

// recordNode writes, through core, the node record of a new identity for
// node id, in state and with priority, and returns the identity.
func recordNode(t *testing.T, core *daemon.Core, id uuid.UUID, state pb.NodeState, priority pb.Priority) *nodefiles.Identity {
	t.Helper()
	identity, err := nodefiles.NewIdentity("node")
	if err != nil {
		t.Fatal(err)
	}
	identity.ID = id
	putNode(t, core, recordstest.NodeOf(t, identity, state, priority))
	return identity
}

// putNode writes rec, through core, in place of the record the store holds of
// its node, if any.
func putNode(t *testing.T, core *daemon.Core, rec *pb.NodeRecord) {
	t.Helper()
	if err := core.UpdateNode(uuid.MustParse(rec.GetId()), func(*pb.NodeRecord) (*pb.NodeRecord, error) { return rec, nil }); err != nil {
		t.Fatal(err)
	}
}

// storeLookup is the member lookup of the peer checks, as core's store
// answers it.
func storeLookup(t *testing.T, core *daemon.Core) ca.MemberLookup {
	return func(id uuid.UUID) ca.Membership {
		rec, _, err := records.Node(core.Store(), id)
		if err != nil {
			t.Errorf("the record of %s: %v", id, err)
		}
		return records.Membership(rec.GetState(), rec.GetCertPublicKey())
	}
}
