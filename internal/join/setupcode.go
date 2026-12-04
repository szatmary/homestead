package join

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/transport"
)

// A new setup code for the admin password (spec §15, "Setup and login"), as
// `homestead reset-password` asks for it on a leader-eligible node. The
// leader makes it; a leader-eligible node that does not lead asks the leader
// for it, with IssueSetupCode. As with RenewCert, the caller's standing, from
// its certificate, is what the leader judges, so the call is never relayed: a
// node that does not lead names the leader, and the caller asks there
// (askLeader).

// IssueSetupCode issues a new setup code (Deps.IssueSetupCode) to the calling
// node: see peer.proto. Only the leader answers; any other node refuses with
// notLeader. The leader answers only a caller that its store records as an
// approved, leader-eligible member (records.CheckReplicator), and refuses any
// other with PermissionDenied. It must be served behind
// transport.RequireNode.
func (s *Server) IssueSetupCode(ctx context.Context, _ *pb.IssueSetupCodeRequest) (*pb.IssueSetupCodeResponse, error) {
	caller, ok := transport.NodeFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeInternal, "join: IssueSetupCode names no calling node: it must be served behind transport.RequireNode")
	}
	if !s.d.IsLeader() {
		return nil, s.notLeader("IssueSetupCode")
	}
	switch err := records.CheckReplicator(s.d.Store(), caller); {
	case errors.Is(err, records.ErrNotReplicator):
		return nil, connect.NewError(connect.CodePermissionDenied, "join: IssueSetupCode: a setup code is issued only to a leader-eligible member: "+err.Error()).WithCause(err)
	case err != nil:
		return nil, storeError(err)
	}
	code, err := s.d.IssueSetupCode(ctx)
	if err != nil {
		return nil, s.leaderError("IssueSetupCode", err)
	}
	return &pb.IssueSetupCodeResponse{SetupCode: code}, nil
}

// SetupCode asks the leader for a new setup code, with IssueSetupCode, and
// returns it. It asks peers in turn, and the leader that any of them names,
// each node once, until one answers (askLeader); client returns the
// PeerService client of the member at addr, over the node's node client.
// The error joins each peer's.
func SetupCode(ctx context.Context, peers []membership.PeerAddr, client func(addr string) pbconnect.PeerServiceClient) (string, error) {
	var code string
	err := askLeader(ctx, peers, func(ctx context.Context, p membership.PeerAddr) error {
		resp, err := client(p.Addr).IssueSetupCode(ctx, &pb.IssueSetupCodeRequest{})
		if err != nil {
			return err
		}
		if resp.GetSetupCode() == "" {
			return errors.New("the leader answered with no setup code")
		}
		code = resp.GetSetupCode()
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("join: no leader issued a setup code: %w", err)
	}
	return code, nil
}
