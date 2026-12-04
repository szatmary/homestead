package clustertest

import (
	"slices"
	"testing"
	"testing/synctest"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// What the local socket asks of a member's Core (Task 19): its status, as
// `homestead status` does.

// Every member reports its role, the leader, and its other approved members
// by name, a worker too, which names them from its member list.
func TestStatusNamesTheLeaderAndThePeers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		ranked := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		all := []*Node{leader, ranked, worker}
		c.Advance(oneRound)
		c.Eventually(leads(leader, all...), "the first node does not lead")
		c.Advance(oneRound)

		for _, tc := range []struct {
			n    *Node
			role pb.NodeRole
		}{
			{leader, pb.NodeRole_NODE_ROLE_LEADER},
			{ranked, pb.NodeRole_NODE_ROLE_RANKED},
			{worker, pb.NodeRole_NODE_ROLE_WORKER},
		} {
			got, err := tc.n.Core.LocalStatus()
			if err != nil {
				t.Fatalf("LocalStatus of %s = %v", tc.n.Name, err)
			}
			if got.GetName() != tc.n.Name || got.GetRole() != tc.role {
				t.Errorf("%s reports itself as %q, %v; want %q, %v", tc.n.Name, got.GetName(), got.GetRole(), tc.n.Name, tc.role)
			}
			if got.GetLeaderId() != leader.Core.ID().String() || got.GetLeaderName() != leader.Name {
				t.Errorf("%s reports the leader %s %q, want %s %q", tc.n.Name, got.GetLeaderId(), got.GetLeaderName(), leader.Core.ID(), leader.Name)
			}
			var names []string
			for _, p := range got.GetPeers() {
				names = append(names, p.GetName())
				if !p.GetConnected() || p.GetSkewed() || p.GetReportedTime() == nil {
					t.Errorf("%s reports its peer %s connected %v, skewed %v, at %v; want connected, not skewed, with the time it reported",
						tc.n.Name, p.GetName(), p.GetConnected(), p.GetSkewed(), p.GetReportedTime())
				}
			}
			var want []string
			for _, other := range all {
				if other != tc.n {
					want = append(want, other.Name)
				}
			}
			if !slices.Equal(names, want) {
				t.Errorf("%s reports the peers %q, want %q, by name", tc.n.Name, names, want)
			}
			if tc.role == pb.NodeRole_NODE_ROLE_RANKED && got.GetMissingDataKey() {
				c.Eventually(func() bool {
					got, err := tc.n.Core.LocalStatus()
					return err == nil && !got.GetMissingDataKey()
				}, "the ranked member reports, for ever, that it holds no data key")
			}
		}
	})
}
