package daemon

import (
	"strings"
	"testing"
	"time"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/nodefiles"
)

func localStatus(t *testing.T, c *Core) *pb.LocalServiceStatusResponse {
	t.Helper()
	status, err := c.LocalStatus()
	if err != nil {
		t.Fatal(err)
	}
	return status
}

// The first node of a cluster, alone, leads it, and has nothing to report.
func TestLocalStatusOfTheFirstNode(t *testing.T) {
	core, _ := bootstrapped(t, clock.NewFake(start))
	got := localStatus(t, core)
	id := core.ID().String()
	switch {
	case got.GetState() != pb.DaemonState_DAEMON_STATE_MEMBER:
		t.Errorf("state %v, want MEMBER", got.GetState())
	case got.GetNodeId() != id || got.GetName() != "first":
		t.Errorf("node %s %q, want %s %q", got.GetNodeId(), got.GetName(), id, "first")
	case got.GetRole() != pb.NodeRole_NODE_ROLE_LEADER:
		t.Errorf("role %v, want LEADER", got.GetRole())
	case got.GetLeaderId() != id || got.GetLeaderName() != "first":
		t.Errorf("leader %s %q, want this node", got.GetLeaderId(), got.GetLeaderName())
	case got.GetCaFingerprint() != core.ClusterFingerprint():
		t.Errorf("CA fingerprint %q, want %q", got.GetCaFingerprint(), core.ClusterFingerprint())
	case len(got.GetPeers()) != 0 || len(got.GetSkewedPairs()) != 0:
		t.Errorf("peers %v and skewed pairs %v, want none", got.GetPeers(), got.GetSkewedPairs())
	case got.GetCertError() != "" || got.GetMissingDataKey() || got.GetOwnRecordMissing():
		t.Errorf("reports a certificate error %q, a missing data key %v, a missing own record %v; want none", got.GetCertError(), got.GetMissingDataKey(), got.GetOwnRecordMissing())
	}
}

// A node whose own record is REMOVED, which removal trimmed to no name (spec
// §5.5), reports the name it was made with, as it does while its record is
// missing: here a worker, whose member list records its removal.
func TestLocalStatusNamesANodeWhoseRecordWasTrimmed(t *testing.T) {
	fake := clock.NewFake(start)
	first, _ := bootstrapped(t, fake)
	dir := workerFiles(t, first, func(w *nodefiles.Identity) []nodefiles.Member {
		list := joinedList(t, first, w)
		list[1] = nodefiles.Member{ID: w.ID, CertPublicKey: list[1].CertPublicKey, State: pb.NodeState_NODE_STATE_REMOVED}
		return list
	})
	worker := newCore(t, dir, fake)
	if got := localStatus(t, worker).GetName(); got != "worker" {
		t.Errorf("the removed worker's status names it %q, want %q, the name it was made with", got, "worker")
	}
}

// A clock outside the node certificate's validity is reported plainly
// (spec §9, "Clocks at boot"), and naming the certificate's bound.
func TestLocalStatusReportsTheCertificatesTime(t *testing.T) {
	fake := clock.NewFake(start)
	core, _ := bootstrapped(t, fake)
	leaf := core.certs.Load().node.Leaf
	for _, c := range []struct {
		at   time.Time
		says []string
	}{
		{leaf.NotBefore.Add(-24 * time.Hour), []string{"before", leaf.NotBefore.UTC().Format(time.RFC3339)}},
		{leaf.NotAfter.Add(time.Hour), []string{"expired", leaf.NotAfter.UTC().Format(time.RFC3339)}},
	} {
		fake.Set(c.at)
		got := localStatus(t, core).GetCertError()
		for _, part := range c.says {
			if !strings.Contains(got, part) {
				t.Errorf("at %v, the certificate error is %q, want it to say %q", c.at, got, part)
			}
		}
	}
	fake.Set(leaf.NotBefore.Add(ca.CertLifetime / 2))
	if got := localStatus(t, core).GetCertError(); got != "" {
		t.Errorf("within the certificate's validity, the certificate error is %q, want none", got)
	}
}
