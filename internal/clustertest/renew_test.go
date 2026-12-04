package clustertest

import (
	"crypto"
	"crypto/x509"
	"errors"
	"io/fs"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/join"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/transport"
)

// Certificate renewal (spec §9). Certificates are valid 30 days, and a node
// renews both of its own, node and web, once two thirds of that has passed,
// when its hostname changes, and when it starts with them expired.

const day = 24 * time.Hour

// heldCerts returns n's node and web certificates, as n's files hold them.
func heldCerts(t *testing.T, n *Node) (node, web *x509.Certificate) {
	t.Helper()
	certs, err := nodefiles.LoadCerts(n.dir)
	if err != nil {
		t.Fatal(err)
	}
	return parseCert(t, certs.Node), parseCert(t, certs.Web)
}

func parseCert(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	cert, err := x509.ParseCertificate(certDER(t, certPEM))
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// validNow returns a condition that holds once n's files hold node and web
// certificates that are valid at the cluster's time now.
func (c *Cluster) validNow(n *Node) func() bool {
	return func() bool {
		now := c.clock.Now()
		node, web := heldCerts(c.t, n)
		for _, cert := range []*x509.Certificate{node, web} {
			if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
				return false
			}
		}
		return true
	}
}

// renewedSince returns a condition that holds once n's files hold node and
// web certificates issued at or after since.
func renewedSince(t *testing.T, n *Node, since time.Time) func() bool {
	return func() bool {
		node, web := heldCerts(t, n)
		return !node.NotBefore.Before(since) && !web.NotBefore.Before(since)
	}
}

// A member whose certificates expired while it was off renews them when it
// starts, and then heartbeats (spec §17 [10]); the leader, off as long,
// renews its own once it leads. Of the calls on a node connection, only
// RenewCert takes an expired certificate, and not from a removed node.
func TestExpiredCertRenews(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		removed := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		all := []*Node{leader, member, removed}
		c.Advance(oneRound)
		c.Eventually(leads(leader, all...), "the first node does not lead")

		for _, n := range all {
			c.Stop(n)
		}
		c.JumpWallClock(31 * day)
		for _, n := range all {
			if c.validNow(n)() {
				t.Fatalf("%s's certificates are valid 31 days after they were issued", n.Name)
			}
		}

		c.Start(leader)
		c.Advance(probation + oneRound)
		c.Eventually(func() bool { return leader.Core.IsLeader() && c.validNow(leader)() },
			"the leader does not renew its own expired certificates once it leads")
		updateNode(t, leader, removed, func(rec *pb.NodeRecord) { rec.State = pb.NodeState_NODE_STATE_REMOVED })

		// The member's expired certificate is refused on every call but
		// RenewCert, and the removed node's on RenewCert too.
		toLeader := transport.WithPeer(t.Context(), leader.Core.ID())
		expired := c.peerService(t, member.addr, nodeCertificate(t, member), leader, leader.addr)
		if _, err := expired.Heartbeat(toLeader, &pb.HeartbeatRequest{}); !errors.Is(err, transport.ErrExpired) {
			t.Errorf("a heartbeat with an expired certificate = %v, want transport.ErrExpired", err)
		}
		gone := c.peerService(t, removed.addr, nodeCertificate(t, removed), leader, leader.addr)
		if _, err := gone.RenewCert(toLeader, &pb.RenewCertRequest{Hostname: removed.hostname}); !errors.Is(err, transport.ErrRemoved) {
			t.Errorf("RenewCert from a removed node = %v, want transport.ErrRemoved", err)
		}

		c.Start(member)
		c.Advance(oneRound)
		c.Eventually(c.validNow(member), "the member does not renew its expired certificates as it starts")
		// Renewed, the member is as a node whose link came back.
		c.Advance(twoRounds)
		c.Eventually(leads(leader, leader, member), "the renewed member does not heartbeat with the leader")

		c.Start(removed)
		c.Advance(oneRound)
		if err := c.stoppedOnItsOwn(removed); !errors.Is(err, daemon.ErrNodeRemoved) {
			t.Fatalf("the removed node stopped with %v, want daemon.ErrNodeRemoved", err)
		}
		// Refused as removed, it renewed nothing, and deleted its
		// certificates with the rest of its cluster files.
		if _, err := nodefiles.LoadCerts(removed.dir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the removed node's certificates: %v, want none", err)
		}
	})
}

// A worker whose certificates expired while it was off renews them as it
// starts, from members.json: its expired certificate takes no heartbeat and
// no member list, so it asks the members whose addresses members.json keeps,
// and checks them against the list there. Renewed, it heartbeats again.
func TestExpiredWorkerRenewsFromItsMemberList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		both := []*Node{leader, worker}
		c.Advance(oneRound)
		c.Eventually(leads(leader, both...), "the worker does not take the first node to lead")
		c.Eventually(func() bool { return cachedMembers(t, worker)[leader.Core.ID()].Addr == leader.addr },
			"the worker's members.json does not hold the leader's address")

		for _, n := range both {
			c.Stop(n)
		}
		c.JumpWallClock(31 * day)
		c.Start(leader)
		c.Advance(probation + oneRound)
		c.Eventually(func() bool { return leader.Core.IsLeader() && c.validNow(leader)() },
			"the leader does not renew its own expired certificates once it leads")

		// Start tells the worker where the leader is only once its first
		// renewal has run, and a failed renewal is tried again only once
		// time passes: renewed now, the worker reached the leader through
		// members.json.
		c.Start(worker)
		if !c.validNow(worker)() {
			t.Fatal("the worker does not renew its expired certificates as it starts, from the addresses in members.json")
		}
		c.Advance(twoRounds)
		c.Eventually(leads(leader, both...), "the renewed worker does not heartbeat with the leader")
	})
}

// Once two thirds of their 30 days have passed, each node renews its
// certificates at its next hourly look, for the keys it holds: the leader
// its own, and the others, a worker among them, from the leader.
func TestRenewalAtTwoThirdsKeepsKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		all := []*Node{leader, member, worker}
		c.Advance(oneRound)
		c.Eventually(leads(leader, all...), "the first node does not lead")

		c.JumpWallClock(21 * day)
		jumped := c.clock.Now()
		c.Advance(time.Hour)
		for _, n := range all {
			c.Eventually(renewedSince(t, n, jumped), n.Name+" does not renew its certificates 21 days after they were issued")
			id, err := nodefiles.LoadIdentity(n.dir)
			if err != nil {
				t.Fatal(err)
			}
			node, web := heldCerts(t, n)
			if !id.CertKey.Public().(interface{ Equal(crypto.PublicKey) bool }).Equal(node.PublicKey) {
				t.Errorf("%s's renewed node certificate is not for its certificate key", n.Name)
			}
			if !id.WebKey.PublicKey.Equal(web.PublicKey) {
				t.Errorf("%s's renewed web certificate is not for its web key", n.Name)
			}
		}
		c.Advance(oneRound)
		c.Eventually(leads(leader, all...), "the nodes do not heartbeat with their renewed certificates")
	})
}

// A node whose machine was renamed while it was off renews its certificates
// as it starts, naming the new hostname, which the leader first writes to
// its node record. The leader, renamed too, does the same for itself.
func TestHostnameChangeRenews(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		both := []*Node{leader, member}
		c.Advance(oneRound)
		c.Eventually(leads(leader, both...), "the first node does not lead")

		for _, n := range both {
			c.Stop(n)
			n.hostname = n.Name + "-renamed"
		}
		for _, n := range both {
			c.Start(n)
		}
		c.Advance(probation + oneRound)
		c.Eventually(leads(leader, both...), "the first node does not lead after the restart")
		for _, n := range both {
			c.Eventually(func() bool {
				certs, err := nodefiles.LoadCerts(n.dir)
				if err != nil {
					t.Fatal(err)
				}
				return namesHostname(t, certs.Node, n.hostname) && namesHostname(t, certs.Web, n.hostname)
			}, n.Name+"'s certificates do not name its new hostname")
			rec, ok, err := records.Node(leader.Core.Store(), n.Core.ID())
			if err != nil || !ok {
				t.Fatalf("the leader holds no record of %s: %v", n.Name, err)
			}
			if rec.GetHostname() != n.hostname {
				t.Errorf("the leader records %s's hostname as %q, want %q", n.Name, rec.GetHostname(), n.hostname)
			}
		}
		c.Eventually(c.storesEqual(both...), "the member's store does not take in the new hostnames")
	})
}

func namesHostname(t *testing.T, certPEM []byte, hostname string) bool {
	t.Helper()
	names, err := ca.NamesHostname(certPEM, hostname)
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// A node that does not lead refuses RenewCert, naming the leader and its
// address, and Renew, which asked it first, asks the leader next. A node that
// knows of no leader says so.
func TestRenewCertOnNonLeaderNamesTheLeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		worker := c.AddMember(pb.Priority_PRIORITY_NEVER, 4)
		all := []*Node{leader, member, worker}
		c.Advance(oneRound)
		c.Eventually(leads(leader, all...), "the first node does not lead")

		// The worker asks, checking each node it calls against the leader's
		// member list.
		fromWorker := func(addr string) pbconnect.PeerServiceClient {
			return c.peerService(t, worker.addr, nodeCertificate(t, worker), leader, addr)
		}
		_, err := fromWorker(member.addr).RenewCert(transport.WithPeer(t.Context(), member.Core.ID()),
			&pb.RenewCertRequest{Hostname: worker.hostname})
		nl, ok := join.AsNotLeader(err)
		if !ok || nl.Leader != leader.Core.ID() || nl.Addr != leader.addr {
			t.Fatalf("RenewCert on a member that does not lead = %v; want a refusal naming %s at %s", err, leader.Core.ID(), leader.addr)
		}

		id, err := nodefiles.LoadIdentity(worker.dir)
		if err != nil {
			t.Fatal(err)
		}
		caPEM, webCAPEM := leader.Core.CACertificates()
		certs, err := join.Renew(t.Context(), join.Renewal{
			ID:       id.ID,
			WebKey:   &id.WebKey.PublicKey,
			Hostname: worker.hostname,
			CAPEM:    caPEM,
			WebCAPEM: webCAPEM,
			Members:  memberLookup(t, leader),
			Now:      worker.clock.Now,
			Peers:    []membership.PeerAddr{{ID: member.Core.ID(), Addr: member.addr}},
			Client:   fromWorker,
		})
		if err != nil {
			t.Fatalf("Renew, asking the member first: %v", err)
		}
		if !namesHostname(t, certs.Node, worker.hostname) {
			t.Fatal("the certificates Renew returned do not name the worker's hostname")
		}

		// Cut off, the worker knows of no leader.
		c.Partition([]*Node{worker}, []*Node{leader, member})
		c.Advance(membership.DownAfter + oneRound)
		if l, ok := worker.Core.Leader(); ok {
			t.Fatalf("the cut-off worker takes %s to lead", l)
		}
		fromMember := c.peerService(t, "tester.test:7443", nodeCertificate(t, member), leader, worker.addr)
		_, err = fromMember.RenewCert(transport.WithPeer(t.Context(), worker.Core.ID()), &pb.RenewCertRequest{Hostname: member.hostname})
		if nl, ok := join.AsNotLeader(err); !ok || nl.Leader != uuid.Nil {
			t.Fatalf("RenewCert on a node that knows of no leader = %v; want a refusal naming none", err)
		}
	})
}
