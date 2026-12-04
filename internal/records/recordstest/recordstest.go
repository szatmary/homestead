// Package recordstest builds the typed records of tests, as records.Check
// accepts them. Only tests import it.
package recordstest

import (
	"testing"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// Node returns a node record of id, in state and with priority, whose content
// records.Check accepts in any state. It carries the three public keys of a
// fresh identity, so no two records share a key. A REMOVED record must be
// stored sticky, as every removal is.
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
// carrying its three public keys.
func NodeOf(t testing.TB, identity *nodefiles.Identity, state pb.NodeState, priority pb.Priority) *pb.NodeRecord {
	t.Helper()
	keys, err := identity.PublicKeys()
	if err != nil {
		t.Fatal(err)
	}
	return &pb.NodeRecord{
		Id:            identity.ID.String(),
		Name:          identity.Name,
		CertPublicKey: keys.Cert,
		WrapPublicKey: keys.Wrap,
		WebPublicKey:  keys.Web,
		State:         state,
		Priority:      priority,
	}
}
