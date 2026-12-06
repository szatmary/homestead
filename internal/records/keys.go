package records

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/mldsa"
	"crypto/x509"
	"fmt"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// The public keys a node record carries. Each has one parser, here: Check
// runs it at intake on every PENDING or APPROVED node record, and every
// reader of the key parses it with it, a copy of the key kept outside the
// store, as in members.json, included (ParseCertKey).

// The fields of a node record that hold its public keys.
const (
	certKeyField = "cert_public_key"
	webKeyField  = "web_public_key"
	wrapKeyField = "wrap_public_key"
)

// CertPublicKey returns n's certificate key, its cert_public_key: the key
// that the node's certificates carry, an ML-DSA-65 public key in PKIX DER. An
// error names the node and the field.
func CertPublicKey(n *pb.NodeRecord) (*mldsa.PublicKey, error) {
	return nodeKey(n, certKeyField, n.GetCertPublicKey(), ParseCertKey)
}

// WebPublicKey returns n's web key, its web_public_key: the key of the web
// certificate that browsers are shown, an ECDSA P-256 public key in PKIX
// DER. An error names the node and the field.
func WebPublicKey(n *pb.NodeRecord) (*ecdsa.PublicKey, error) {
	return nodeKey(n, webKeyField, n.GetWebPublicKey(), parseWebKey)
}

// WrapPublicKey returns n's wrapping key, its wrap_public_key: the key the
// data key is wrapped to for the node, a nodefiles.WrapKEM public key. An
// error names the node and the field.
func WrapPublicKey(n *pb.NodeRecord) (hpke.PublicKey, error) {
	return nodeKey(n, wrapKeyField, n.GetWrapPublicKey(), parseWrapKey)
}

// nodeKey parses value, the public key that n holds in field, with parse.
func nodeKey[K any](n *pb.NodeRecord, field string, value []byte, parse func([]byte) (K, error)) (K, error) {
	key, err := parse(value)
	if err != nil {
		var zero K
		return zero, fmt.Errorf("records: node %s: %s: %w", n.GetId(), field, err)
	}
	return key, nil
}

// checkNodeKeys applies Check's rule of public keys to n, a PENDING or
// APPROVED node record: each of its three keys is there, and parses as its
// kind.
func checkNodeKeys(n *pb.NodeRecord) error {
	for _, key := range []struct {
		field string
		value []byte
		parse func([]byte) error
	}{
		{certKeyField, n.GetCertPublicKey(), func(b []byte) error { _, err := ParseCertKey(b); return err }},
		{wrapKeyField, n.GetWrapPublicKey(), func(b []byte) error { _, err := parseWrapKey(b); return err }},
		{webKeyField, n.GetWebPublicKey(), func(b []byte) error { _, err := parseWebKey(b); return err }},
	} {
		if len(key.value) == 0 {
			return fmt.Errorf("it is %v but has no %s", n.GetState(), key.field)
		}
		if err := key.parse(key.value); err != nil {
			return fmt.Errorf("%s: %w", key.field, err)
		}
	}
	return nil
}

// ParseCertKey parses der as a certificate key, a node record's
// cert_public_key: an ML-DSA-65 public key in PKIX DER.
func ParseCertKey(der []byte) (*mldsa.PublicKey, error) {
	const want = "ML-DSA-65"
	key, err := parsePKIX[*mldsa.PublicKey](der, want)
	if err != nil {
		return nil, err
	}
	if params := key.Parameters(); params != mldsa.MLDSA65() {
		return nil, fmt.Errorf("it is %v, want %s", params, want)
	}
	return key, nil
}

// parseWebKey parses der as a web key: an ECDSA P-256 public key in PKIX DER.
func parseWebKey(der []byte) (*ecdsa.PublicKey, error) {
	const want = "ECDSA P-256"
	key, err := parsePKIX[*ecdsa.PublicKey](der, want)
	if err != nil {
		return nil, err
	}
	if key.Curve != elliptic.P256() {
		return nil, fmt.Errorf("it is ECDSA %s, want %s", key.Curve.Params().Name, want)
	}
	return key, nil
}

// parseWrapKey parses b as a wrapping key: a public key of
// nodefiles.WrapKEM, the KEM of every wrap.
func parseWrapKey(b []byte) (hpke.PublicKey, error) {
	key, err := nodefiles.WrapKEM().NewPublicKey(b)
	if err != nil {
		return nil, fmt.Errorf("it does not parse as a MLKEM768-X25519 key: %w", err)
	}
	return key, nil
}

// parsePKIX parses der, a public key in PKIX DER, which must be a K. want
// names the key wanted, for an error.
func parsePKIX[K any](der []byte, want string) (K, error) {
	var zero K
	key, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return zero, fmt.Errorf("it does not parse as %s: %w", want, err)
	}
	k, ok := key.(K)
	if !ok {
		return zero, fmt.Errorf("it is a %T, want %s", key, want)
	}
	return k, nil
}
