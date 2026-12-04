// Package recordstest builds the typed records of tests, as records.Check
// accepts them. Only tests import it.
package recordstest

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// Node returns a node record of id, in state and with priority, whose content
// records.Check accepts in any state. It carries the three public keys of a
// fresh identity, so no two records share a key. A REMOVED record must be
// stored sticky, as every removal is.
//
// Every record names the hostname "node". A PENDING record carries the join
// code "123456", and a join that began at PendingSince.
func Node(t testing.TB, id uuid.UUID, state pb.NodeState, priority pb.Priority) *pb.NodeRecord {
	t.Helper()
	identity, err := nodefiles.NewIdentity("node")
	if err != nil {
		t.Fatal(err)
	}
	identity.ID = id
	return NodeOf(t, identity, state, priority)
}

// NodeOf returns the node record of identity, in state and with priority,
// carrying its three public keys, as Node describes.
func NodeOf(t testing.TB, identity *nodefiles.Identity, state pb.NodeState, priority pb.Priority) *pb.NodeRecord {
	t.Helper()
	keys, err := identity.PublicKeys()
	if err != nil {
		t.Fatal(err)
	}
	n := &pb.NodeRecord{
		Id:            identity.ID.String(),
		Name:          identity.Name,
		Hostname:      "node",
		CertPublicKey: keys.Cert,
		WrapPublicKey: keys.Wrap,
		WebPublicKey:  keys.Web,
		State:         state,
		Priority:      priority,
	}
	if state == pb.NodeState_NODE_STATE_PENDING {
		n.JoinCode = "123456"
		n.PendingSince = timestamppb.New(PendingSince)
	}
	return n
}

// PendingSince is when the join of every PENDING record that Node and NodeOf
// return began.
var PendingSince = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
