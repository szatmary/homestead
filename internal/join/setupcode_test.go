package join_test

import (
	"reflect"
	"testing"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/transport"
)

// The renewing fixture serves IssueSetupCode too: its leader, and a node,
// the asker, that asks it for a setup code.

// completesSetup fails the test unless code sets the admin password on core.
func completesSetup(t *testing.T, core *daemon.Core, code string) {
	t.Helper()
	svc, err := core.Auth()
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.CompleteSetup(code, "a long enough password", "192.0.2.1"); err != nil {
		t.Fatalf("CompleteSetup with the code the leader issued = %v", err)
	}
}

// A member that does not lead refuses IssueSetupCode, naming the leader, and
// SetupCode asks the leader next, which issues a code that sets the admin
// password.
func TestSetupCodeAsksTheLeaderThatARefusalNames(t *testing.T) {
	r := newRenewing(t)
	follower := r.follower(t, r.leader.ID, r.leaderAddr, true)
	_, err := peerClient(t, r.asker, follower.Addr).IssueSetupCode(transport.WithPeer(t.Context(), follower.ID), &pb.IssueSetupCodeRequest{})
	if nl, ok := join.AsNotLeader(err); !ok || nl.Leader != r.leader.ID || nl.Addr != r.leaderAddr {
		t.Fatalf("IssueSetupCode on a member that does not lead = %v; want a refusal naming the leader", err)
	}

	var called calls
	code, err := join.SetupCode(t.Context(), []membership.PeerAddr{follower}, called.client(t, r.asker))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{follower.Addr, r.leaderAddr}; !reflect.DeepEqual(called.called(), want) {
		t.Errorf("SetupCode called %v, want %v", called.called(), want)
	}
	completesSetup(t, r.core, code)
}

// The leader issues a code only to a caller its store records as an
// approved, leader-eligible member: any other is refused, and the code
// outstanding stands.
func TestIssueSetupCodeRefusesACallerThatIsNotLeaderEligible(t *testing.T) {
	for _, tc := range []struct {
		name     string
		state    pb.NodeState
		priority pb.Priority
	}{
		{"a worker", pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NEVER},
		{"a pending node", pb.NodeState_NODE_STATE_PENDING, pb.Priority_PRIORITY_NORMAL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRenewing(t)
			recordNode(t, r.core, r.asker.ID, tc.state, tc.priority)
			svc, err := r.core.Auth()
			if err != nil {
				t.Fatal(err)
			}
			outstanding, err := svc.IssueSetupCode(t.Context())
			if err != nil {
				t.Fatal(err)
			}

			_, err = peerClient(t, r.asker, r.leaderAddr).IssueSetupCode(transport.WithPeer(t.Context(), r.leader.ID), &pb.IssueSetupCodeRequest{})
			wantCode(t, err, connect.CodePermissionDenied, "leader-eligible")
			completesSetup(t, r.core, outstanding)
		})
	}
}

// A node the leader knows nothing of is refused too.
func TestIssueSetupCodeRefusesAnUnknownCaller(t *testing.T) {
	r := newRenewing(t)
	stranger := r.nodes.AddNode(t)
	_, err := peerClient(t, stranger, r.leaderAddr).IssueSetupCode(transport.WithPeer(t.Context(), r.leader.ID), &pb.IssueSetupCodeRequest{})
	wantCode(t, err, connect.CodePermissionDenied, stranger.ID.String())
}
