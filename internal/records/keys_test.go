package records

import (
	"bytes"
	"strings"
	"testing"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/records/recordstest"
)

// The keys a node record carries parse to the public keys of the identity
// whose record it is.
func TestNodePublicKeysAreTheIdentitys(t *testing.T) {
	id, err := nodefiles.NewIdentity("node")
	if err != nil {
		t.Fatal(err)
	}
	n := recordstest.NodeOf(t, id, pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)

	if cert, err := CertPublicKey(n); err != nil || !cert.Equal(id.CertKey.PublicKey()) {
		t.Errorf("CertPublicKey = %v, %v; want the identity's certificate key", cert, err)
	}
	if web, err := WebPublicKey(n); err != nil || !web.Equal(&id.WebKey.PublicKey) {
		t.Errorf("WebPublicKey = %v, %v; want the identity's web key", web, err)
	}
	if wrap, err := WrapPublicKey(n); err != nil || !bytes.Equal(wrap.Bytes(), id.WrapKey.PublicKey().Bytes()) {
		t.Errorf("WrapPublicKey = %v, %v; want the identity's wrapping key", wrap, err)
	}
}

// A key that does not parse as its kind is an error naming the node and the
// field that holds it.
func TestNodePublicKeyErrorsNameTheNodeAndTheField(t *testing.T) {
	wrong := newWrongKeys(t)
	n := recordstest.Node(t, uuid.New(), pb.NodeState_NODE_STATE_APPROVED, pb.Priority_PRIORITY_NORMAL)
	n.CertPublicKey, n.WebPublicKey, n.WrapPublicKey = wrong.p256, wrong.p384, wrong.garbage

	for field, parse := range map[string]func(*pb.NodeRecord) error{
		"cert_public_key": func(n *pb.NodeRecord) error { _, err := CertPublicKey(n); return err },
		"web_public_key":  func(n *pb.NodeRecord) error { _, err := WebPublicKey(n); return err },
		"wrap_public_key": func(n *pb.NodeRecord) error { _, err := WrapPublicKey(n); return err },
	} {
		if err := parse(n); err == nil || !strings.Contains(err.Error(), n.GetId()) || !strings.Contains(err.Error(), field) {
			t.Errorf("parsing the %s of a record with a wrong key = %v, want an error naming node %s and the field", field, err, n.GetId())
		}
	}
}
