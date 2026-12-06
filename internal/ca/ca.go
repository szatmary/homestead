// Package ca creates the cluster's two certificate authorities, signs the
// certificates they issue, and decides whether a peer's certificate is
// acceptable.
//
// The cluster CA is ML-DSA-65 (spec §4, §9). It signs node certificates,
// which carry a node's ML-DSA-65 key and are its identity. The web CA is
// ECDSA P-256. It signs only the web certificates that browsers are shown,
// because browsers cannot verify ML-DSA. Nothing trusts the web CA, or any
// ECDSA certificate, for node identity.
package ca

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

const (
	// CertLifetime is how long a node certificate, and a web certificate, is
	// valid.
	CertLifetime = 30 * 24 * time.Hour

	caLifetimeYears = 10
	// backdate tolerates small clock differences between machines.
	backdate = 5 * time.Minute
)

// Create makes the cluster CA: a self-signed ML-DSA-65 certificate, valid for
// ten years, that signs node certificates.
func Create(now time.Time) (certPEM []byte, key *mldsa.PrivateKey, err error) {
	key, err = mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		return nil, nil, fmt.Errorf("ca: generate the cluster CA key: %w", err)
	}
	certPEM, err = selfSign(key, "Homestead cluster CA", now)
	if err != nil {
		return nil, nil, err
	}
	return certPEM, key, nil
}

// CreateWebCA makes the web CA: a self-signed ECDSA P-256 certificate, valid
// for ten years, that signs web certificates and nothing else.
func CreateWebCA(now time.Time) (certPEM []byte, key *ecdsa.PrivateKey, err error) {
	key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("ca: generate the web CA key: %w", err)
	}
	certPEM, err = selfSign(key, "Homestead cluster web CA", now)
	if err != nil {
		return nil, nil, err
	}
	return certPEM, key, nil
}

// selfSign makes a self-signed CA certificate for key with the common name
// name, valid for ten years, that signs leaf certificates and no other CA's.
func selfSign(key crypto.Signer, name string, now time.Time) ([]byte, error) {
	serial, err := newSerial()
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             now.Add(-backdate),
		NotAfter:              now.AddDate(caLifetimeYears, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return nil, fmt.Errorf("ca: sign the %s certificate: %w", name, err)
	}
	return encodePEM(der), nil
}

// Fingerprint is the hex SHA-256 of the certificate's DER encoding. The
// cluster CA's is the cluster's identity.
func Fingerprint(certPEM []byte) (string, error) {
	cert, err := parseCertPEM(certPEM)
	if err != nil {
		return "", fmt.Errorf("ca: fingerprint: %w", err)
	}
	return CertFingerprint(cert), nil
}

// CertFingerprint is Fingerprint, of a certificate already parsed.
func CertFingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

// ParseCACert parses a CA certificate, the cluster CA's or the web CA's: input
// holding exactly one PEM certificate and nothing else but whitespace, which
// must be a CA certificate. It does not look at the key; ParseClusterCA adds
// the cluster CA's rule.
func ParseCACert(caCertPEM []byte) (*x509.Certificate, error) {
	return parseCA(caCertPEM, "CA")
}

// ParseClusterCA parses the cluster CA certificate as ParseCACert does, and
// also requires its ML-DSA-65 key, so that the web CA, or a CA with any other
// key, is never taken for it. Whatever trusts the cluster CA reads it with
// ParseClusterCA: VerifyChain, VerifyPeer, SignNode, and a client that pins it.
func ParseClusterCA(caCertPEM []byte) (*x509.Certificate, error) {
	cert, err := parseCA(caCertPEM, "cluster CA")
	if err != nil {
		return nil, err
	}
	if !isNodeKey(cert) {
		return nil, fmt.Errorf("ca: cluster CA certificate: its key is %s, want ML-DSA-65", keyName(cert))
	}
	return cert, nil
}

// parseCA parses input holding exactly one PEM certificate, which must be a
// CA certificate. which names the CA in errors.
func parseCA(certPEM []byte, which string) (*x509.Certificate, error) {
	cert, err := parseCertPEM(certPEM)
	if err != nil {
		return nil, fmt.Errorf("ca: %s certificate: %w", which, err)
	}
	if !cert.IsCA {
		return nil, fmt.Errorf("ca: %s certificate: %q is not a CA certificate", which, cert.Subject.CommonName)
	}
	return cert, nil
}

// isNodeKey reports whether cert's public key is ML-DSA-65, the key of the
// cluster CA and of every node certificate.
func isNodeKey(cert *x509.Certificate) bool {
	pub, ok := cert.PublicKey.(*mldsa.PublicKey)
	return ok && pub.Parameters() == mldsa.MLDSA65()
}

// keyName names cert's public key: its ML-DSA parameter set, or for any other
// key its algorithm.
func keyName(cert *x509.Certificate) string {
	if pub, ok := cert.PublicKey.(*mldsa.PublicKey); ok {
		return pub.Parameters().String()
	}
	return cert.PublicKeyAlgorithm.String()
}

// ClusterDNSName is the cluster's name on the local network. Every node
// certificate and web certificate carries it, so a client that reaches any
// node by this name can verify that node.
const ClusterDNSName = "homestead" + mdnsSuffix

// SignNode issues a node certificate, signed by the cluster CA: a
// server-and-client certificate for pub, which must be an ML-DSA-65 key, with
// the node UUID as the subject common name. Its DNS names are the hostname,
// the hostname under .local, and ClusterDNSName. One trailing ".local" (in any
// case) and a trailing dot are removed from hostname first, so "kitchen.local"
// and "kitchen" give the same names. A hostname that is empty once they are
// removed is an error.
func SignNode(caCertPEM []byte, caKey *mldsa.PrivateKey, pub *mldsa.PublicKey,
	id uuid.UUID, hostname string, now time.Time) ([]byte, error) {
	const what = "certificate"
	if params := pub.Parameters(); params != mldsa.MLDSA65() {
		return nil, fmt.Errorf("ca: %s for node %s: its key is %v, want ML-DSA-65", what, id, params)
	}
	template, err := leafTemplate(what, id, hostname, now, x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth)
	if err != nil {
		return nil, err
	}
	caCert, err := ParseClusterCA(caCertPEM)
	if err != nil {
		return nil, err
	}
	return issue(what, id, template, caCert, pub, caKey)
}

// SignWeb issues a node's web certificate, the one browsers are shown, signed
// by the web CA: a server certificate for pub, which must be an ECDSA P-256
// key, with the same subject, DNS names, and lifetime as the node certificate
// SignNode issues for id, hostname, and now.
func SignWeb(webCACertPEM []byte, webCAKey *ecdsa.PrivateKey, pub *ecdsa.PublicKey,
	id uuid.UUID, hostname string, now time.Time) ([]byte, error) {
	const what = "web certificate"
	if pub.Curve != elliptic.P256() {
		return nil, fmt.Errorf("ca: %s for node %s: its key is ECDSA %s, want ECDSA P-256", what, id, pub.Curve.Params().Name)
	}
	template, err := leafTemplate(what, id, hostname, now, x509.ExtKeyUsageServerAuth)
	if err != nil {
		return nil, err
	}
	webCACert, err := parseCA(webCACertPEM, "web CA")
	if err != nil {
		return nil, err
	}
	return issue(what, id, template, webCACert, pub, webCAKey)
}

// leafTemplate returns the template of a certificate for node id: the UUID as
// the subject common name, the DNS names SignNode describes for hostname,
// valid for CertLifetime from now, for digital signatures with the given
// extended key usages. what names the certificate in errors.
func leafTemplate(what string, id uuid.UUID, hostname string, now time.Time, usages ...x509.ExtKeyUsage) (*x509.Certificate, error) {
	name := bareHostname(hostname)
	if name == "" {
		return nil, fmt.Errorf("ca: %s for node %s: hostname %q is empty after removing any trailing dot and %q suffix", what, id, hostname, mdnsSuffix)
	}
	serial, err := newSerial()
	if err != nil {
		return nil, err
	}
	return &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: id.String()},
		NotBefore:    now.Add(-backdate),
		NotAfter:     now.Add(CertLifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  usages,
		DNSNames:     dnsNames(name),
	}, nil
}

// dnsNames returns the DNS names of a certificate for the bare hostname
// name: name, name under .local, and ClusterDNSName.
func dnsNames(name string) []string {
	return []string{name, name + mdnsSuffix, ClusterDNSName}
}

// issue signs the certificate that template describes, for pub, with the CA
// certificate parent and its key parentKey. what names the certificate, and
// id its node, in errors.
func issue(what string, id uuid.UUID, template, parent *x509.Certificate, pub crypto.PublicKey, parentKey crypto.Signer) ([]byte, error) {
	der, err := x509.CreateCertificate(rand.Reader, template, parent, pub, parentKey)
	if err != nil {
		return nil, fmt.Errorf("ca: sign %s for node %s: %w", what, id, err)
	}
	return encodePEM(der), nil
}

// mdnsSuffix is the multicast DNS domain.
const mdnsSuffix = ".local"

// maxLabelLen is the most characters a DNS label may hold.
const maxLabelLen = 63

// CheckLabel returns an error unless label is one DNS label: 1 to 63 ASCII
// letters, digits and hyphens, beginning and ending with a letter or digit.
// A machine's hostname, which its certificates name, is one (records.Check),
// and so is each label of a node address's hostname (transport.ParseNodeAddr).
func CheckLabel(label string) error {
	if len(label) < 1 || len(label) > maxLabelLen {
		return fmt.Errorf("the label %q is not 1 to %d characters long", label, maxLabelLen)
	}
	for i := range len(label) {
		ch := label[i]
		letterOrDigit := 'a' <= ch && ch <= 'z' || 'A' <= ch && ch <= 'Z' || '0' <= ch && ch <= '9'
		inner := i > 0 && i < len(label)-1
		if !letterOrDigit && !(ch == '-' && inner) {
			return fmt.Errorf("the label %q holds %q, where only letters, digits and inner hyphens may be", label, ch)
		}
	}
	return nil
}

// HostnameLabel returns a machine's hostname as the one DNS label that its
// certificates name: with a trailing dot, then one trailing ".local" in any
// case, removed, as macOS may report it. A hostname that is not one label once
// they are removed is an error naming it.
func HostnameLabel(hostname string) (string, error) {
	label := bareHostname(hostname)
	if err := CheckLabel(label); err != nil {
		return "", fmt.Errorf("ca: the hostname %q is not one DNS label, as a node's must be: %w", hostname, err)
	}
	return label, nil
}

// bareHostname removes a trailing dot, then one trailing ".local" in any case.
func bareHostname(hostname string) string {
	name := strings.TrimSuffix(hostname, ".")
	if len(name) >= len(mdnsSuffix) && strings.EqualFold(name[len(name)-len(mdnsSuffix):], mdnsSuffix) {
		name = name[:len(name)-len(mdnsSuffix)]
	}
	return name
}

// NeedsRenewal reports whether two thirds of the certificate's lifetime has
// passed.
func NeedsRenewal(certPEM []byte, now time.Time) (bool, error) {
	cert, err := parseCertPEM(certPEM)
	if err != nil {
		return false, fmt.Errorf("ca: certificate: %w", err)
	}
	renewAt := cert.NotBefore.Add(cert.NotAfter.Sub(cert.NotBefore) * 2 / 3)
	return !now.Before(renewAt), nil
}

// NamesHostname reports whether certPEM, a node or web certificate, names
// hostname: whether its DNS names are exactly those that SignNode gives a
// certificate for hostname.
func NamesHostname(certPEM []byte, hostname string) (bool, error) {
	cert, err := parseCertPEM(certPEM)
	if err != nil {
		return false, fmt.Errorf("ca: certificate: %w", err)
	}
	return slices.Equal(cert.DNSNames, dnsNames(bareHostname(hostname))), nil
}

// ParseNodeID parses s as a node's id, as the cluster writes it in records,
// heartbeats and requests: a UUID in canonical text form, other than the nil
// UUID, which names no node.
func ParseNodeID(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, fmt.Errorf("%q is not a UUID: %w", s, err)
	}
	if id.String() != s {
		return uuid.Nil, fmt.Errorf("%q is not a UUID in canonical form, %s", s, id)
	}
	if id == uuid.Nil {
		return uuid.Nil, errors.New("the nil UUID names no node")
	}
	return id, nil
}

// PeerID returns the node id carried in the certificate's subject, which
// must be one as ParseNodeID reads it.
func PeerID(cert *x509.Certificate) (uuid.UUID, error) {
	id, err := ParseNodeID(cert.Subject.CommonName)
	if err != nil {
		return uuid.Nil, fmt.Errorf("ca: the certificate's subject names no node: %w", err)
	}
	return id, nil
}

func newSerial() (*big.Int, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("ca: generate serial number: %w", err)
	}
	return serial, nil
}

func encodePEM(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// pemBegin starts the first line of every PEM block.
var pemBegin = []byte("-----BEGIN ")

// parseCertPEM parses input holding exactly one PEM certificate; anything but
// whitespace before or after it is an error. Callers prefix errors with which
// certificate it is.
func parseCertPEM(certPEM []byte) (*x509.Certificate, error) {
	input := bytes.TrimLeftFunc(certPEM, unicode.IsSpace)
	block, rest := pem.Decode(input)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("input is not a PEM certificate")
	}
	// pem.Decode skips whatever precedes the block it returns, blocks it
	// cannot parse included, so the input must begin with the block's BEGIN
	// line and hold no other before the block ends.
	if bytes.LastIndex(input[:len(input)-len(rest)], pemBegin) != 0 {
		return nil, errors.New("unexpected data before the PEM certificate")
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("unexpected data after the PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse certificate: %w", err)
	}
	return cert, nil
}
