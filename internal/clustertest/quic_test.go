package clustertest

import (
	"crypto/tls"
	"errors"
	"net"
	"testing"
	"testing/synctest"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/transport"
)

// h3Client returns a node client over QUIC that calls from n's machine,
// presenting n's certificate, and checks the server against the cluster CA
// and the member list of checker's store.
func (c *Cluster) h3Client(t *testing.T, n, checker *Node) *transport.H3Client {
	t.Helper()
	cert := nodeCertificate(t, n)
	caPEM, _ := checker.Core.CACertificates()
	verify, err := ca.VerifyPeer(caPEM, memberLookup(t, checker), checker.clock.Now, false)
	if err != nil {
		t.Fatal(err)
	}
	client := transport.NodeH3Client(c.net.dialer(n.addr),
		func() (net.PacketConn, error) { return c.packetListener(n)(":0") },
		func() (*tls.Certificate, error) { return cert, nil },
		func(bool) func([][]byte) error { return verify })
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	return client
}

// The machines carry UDP between them, so a node's port answers a node's
// call over QUIC, as over TCP: here a heartbeat that carries nothing,
// which PeerService refuses as invalid. A cut link drops the datagrams:
// a call across it gets no answer.
func TestNodesCallEachOtherOverQUIC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(t)
		leader := c.Init()
		member := c.AddMember(pb.Priority_PRIORITY_NORMAL, 3)
		c.Advance(oneRound)
		c.Eventually(leads(leader, leader, member), "the first node does not lead")

		heartbeat := func() error {
			_, err := peerServiceOver(c.h3Client(t, member, leader).Client, leader.addr).Heartbeat(transport.WithPeer(t.Context(), leader.Core.ID()), &pb.HeartbeatRequest{})
			return err
		}
		err := heartbeat()
		if e, ok := errors.AsType[*connect.Error](err); !ok || !e.IsRemote() || e.Code() != connect.CodeInvalidArgument {
			t.Fatalf("a heartbeat over QUIC = %v, want the leader's refusal of it as invalid", err)
		}
		c.Cut(leader, member)
		if err := heartbeat(); err == nil || connect.CodeOf(err) == connect.CodeInvalidArgument {
			t.Errorf("a heartbeat over QUIC across a cut link = %v, want no answer", err)
		}
	})
}
