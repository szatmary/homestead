package clustertest

import (
	"testing"
	"testing/synctest"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// The data key's wraps (spec §8). The leader's housekeeping writes each
// member's wrap; a member opens secrets with the data key from its own.

// AddMember writes the member's node record, and no wrap. The clock stands
// still throughout, so neither housekeeping's interval nor its look at who
// leads sets it off: the leader's housekeeping runs because the record
// changed.
func TestAddedMemberGetsItsWrapFromHousekeeping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		dk, err := leader.Core.Keyring().Current(leader.Core.Store())
		if err != nil {
			t.Fatal(err)
		}
		wrap := store.Key{Kind: store.KindKeyWrap, ID: records.KeyWrapID(dk.ID, member.Core.ID())}

		c.Eventually(holds(t, member, wrap), "the new member's wrap does not reach it")
		if by := held(t, member, wrap).Stamp.Node; by != leader.Core.ID() {
			t.Fatalf("the new member's wrap was written by %s, want the leader, %s", by, leader.Core.ID())
		}
		if got, want := opened(t, member, secrets.SecretCAKey), opened(t, leader, secrets.SecretCAKey); got != want {
			t.Fatalf("the new member opens %s to a value other than the leader's", secrets.SecretCAKey)
		}
	})
}

// A key wrap for a member that the member cannot unwrap is well-formed, so it
// replicates. The member keeps running, with every other key, and starts
// again on the same store.
func TestMemberKeepsRunningPastAWrapItCannotUnwrap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, member), "the first node does not lead")

		// A data key wrapped for the member with the leader's wrapping key.
		own, ok, err := records.Node(leader.Core.Store(), leader.Core.ID())
		if err != nil || !ok {
			t.Fatalf("the leader holds no record of itself: %v", err)
		}
		bad, err := secrets.NewDataKey()
		if err != nil {
			t.Fatal(err)
		}
		to, err := records.WrapPublicKey(own)
		if err != nil {
			t.Fatal(err)
		}
		k, wrap, err := secrets.WrapRecord(bad, leader.Core.ClusterFingerprint(), member.Core.ID(), to)
		if err != nil {
			t.Fatal(err)
		}
		if err := leader.Core.Write(k, wrap, false); err != nil {
			t.Fatal(err)
		}
		c.Eventually(holds(t, member, k), "the wrap does not reach the member")

		c.Advance(twoRounds)
		writeSecret(t, leader, "after", "v")
		c.Eventually(c.storesEqual(leader, member), "the member does not go on following the leader")
		if _, err := member.Core.Keyring().OpenSecret(member.Core.Store(), secrets.SecretCAKey); err != nil {
			t.Errorf("the member cannot open %s beside the wrap it cannot unwrap: %v", secrets.SecretCAKey, err)
		}
		c.Stop(member) // fails the test if the member had stopped with an error
		c.Start(member)
	})
}
