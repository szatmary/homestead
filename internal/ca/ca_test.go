package ca

import (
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
	"testing"
	"time"

	"github.com/google/uuid"
)

var epoch = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

const day = 24 * time.Hour

// newMLDSAKey returns a fresh ML-DSA key of the given parameter set.
func newMLDSAKey(t *testing.T, params mldsa.Parameters) *mldsa.PrivateKey {
	t.Helper()
	key, err := mldsa.GenerateKey(params)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// newNodeKey returns a fresh ML-DSA-65 key, the kind of key every node
// certificate carries.
func newNodeKey(t *testing.T) *mldsa.PrivateKey { return newMLDSAKey(t, mldsa.MLDSA65()) }

// newECDSAKey returns a fresh ECDSA key on curve, the kind of key every web
// certificate carries when curve is P-256.
func newECDSAKey(t *testing.T, curve elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func newCA(t *testing.T) ([]byte, *mldsa.PrivateKey) {
	t.Helper()
	certPEM, key, err := Create(epoch)
	if err != nil {
		t.Fatal(err)
	}
	return certPEM, key
}

func newWebCA(t *testing.T) ([]byte, *ecdsa.PrivateKey) {
	t.Helper()
	certPEM, key, err := CreateWebCA(epoch)
	if err != nil {
		t.Fatal(err)
	}
	return certPEM, key
}

// selfSignedCA returns the PEM of a CA certificate for key, which may be of
// a kind that neither Create nor CreateWebCA makes.
func selfSignedCA(t *testing.T, key crypto.Signer) []byte {
	t.Helper()
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "another CA"},
		NotBefore:             epoch.Add(-backdate),
		NotAfter:              epoch.AddDate(caLifetimeYears, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return encodePEM(der)
}

func parsePEM(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("no PEM block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func publicKeyDER(t *testing.T, pub any) []byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// member is a node certificate signed by a CA, plus the lookup that knows it.
type member struct {
	id      uuid.UUID
	rawCert []byte
	pubDER  []byte
}

func newMember(t *testing.T, caPEM []byte, caKey *mldsa.PrivateKey, now time.Time) member {
	t.Helper()
	key := newNodeKey(t)
	id := uuid.New()
	certPEM, err := SignNode(caPEM, caKey, key.PublicKey(), id, "kitchen", now)
	if err != nil {
		t.Fatal(err)
	}
	return member{id: id, rawCert: parsePEM(t, certPEM).Raw, pubDER: publicKeyDER(t, key.PublicKey())}
}

// lookup is a member list that gives m the membership given and has no record
// of any other node.
func (m member) lookup(membership Membership) MemberLookup {
	return func(id uuid.UUID) Membership {
		if id != m.id {
			return NotMember()
		}
		return membership
	}
}

// approved is a member list in which m is an approved member with its key.
func (m member) approved() MemberLookup { return m.lookup(Approved(m.pubDER)) }

func at(t time.Time) func() time.Time { return func() time.Time { return t } }

func mustVerifier(t *testing.T, caPEM []byte, lookup MemberLookup, now func() time.Time, allowExpired bool) func([][]byte) error {
	t.Helper()
	verify, err := VerifyPeer(caPEM, lookup, now, allowExpired)
	if err != nil {
		t.Fatal(err)
	}
	return verify
}

func mustServerVerifier(t *testing.T, caPEM []byte, now func() time.Time) func([][]byte) error {
	t.Helper()
	verify, err := VerifyServer(caPEM, now)
	if err != nil {
		t.Fatal(err)
	}
	return verify
}

// verifiers returns every check of a node's certificates against the CA,
// VerifyChain's, VerifyPeer's and VerifyServer's, each reduced to its error.
// VerifyServer consults no member list, so lookup is VerifyPeer's alone.
func verifiers(t *testing.T, caPEM []byte, lookup MemberLookup, now func() time.Time) map[string]func([][]byte) error {
	t.Helper()
	chain, err := VerifyChain(caPEM, now)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]func([][]byte) error{
		"VerifyChain": func(rawCerts [][]byte) error {
			_, _, err := chain(rawCerts)
			return err
		},
		"VerifyPeer":   mustVerifier(t, caPEM, lookup, now, false),
		"VerifyServer": mustServerVerifier(t, caPEM, now),
	}
}

// wantCA fails the test unless cert is a self-signed CA certificate named
// commonName, valid for ten years from epoch, that signs certificates directly
// and no other CA's.
func wantCA(t *testing.T, cert *x509.Certificate, commonName string) {
	t.Helper()
	if cert.Subject.CommonName != commonName {
		t.Errorf("subject CN = %q, want %q", cert.Subject.CommonName, commonName)
	}
	if !cert.IsCA || !cert.BasicConstraintsValid || cert.MaxPathLen != 0 || !cert.MaxPathLenZero {
		t.Errorf("not a path-length-zero CA: %+v", cert)
	}
	if cert.KeyUsage != x509.KeyUsageCertSign {
		t.Errorf("key usage = %v, want CertSign", cert.KeyUsage)
	}
	if !cert.NotBefore.Equal(epoch.Add(-5 * time.Minute)) {
		t.Errorf("NotBefore = %v", cert.NotBefore)
	}
	if !cert.NotAfter.Equal(epoch.AddDate(10, 0, 0)) {
		t.Errorf("NotAfter = %v", cert.NotAfter)
	}
	if err := cert.CheckSignatureFrom(cert); err != nil {
		t.Errorf("not self-signed: %v", err)
	}
}

func TestCreateIsTenYearSelfSignedMLDSA65CA(t *testing.T) {
	caPEM, key := newCA(t)
	cert := parsePEM(t, caPEM)
	wantCA(t, cert, "Homestead cluster CA")
	if pub, ok := cert.PublicKey.(*mldsa.PublicKey); !ok || pub.Parameters() != mldsa.MLDSA65() || !key.PublicKey().Equal(pub) {
		t.Errorf("certificate key %T does not match the returned ML-DSA-65 key", cert.PublicKey)
	}
	if key.PublicKey().Parameters() != mldsa.MLDSA65() {
		t.Errorf("returned key is %v, want ML-DSA-65", key.PublicKey().Parameters())
	}
	if cert.SignatureAlgorithm != x509.MLDSA65 {
		t.Errorf("signature algorithm = %v, want ML-DSA-65", cert.SignatureAlgorithm)
	}
}

func TestCreateWebCAIsTenYearSelfSignedP256CA(t *testing.T) {
	caPEM, key := newWebCA(t)
	cert := parsePEM(t, caPEM)
	wantCA(t, cert, "Homestead cluster web CA")
	if key.Curve != elliptic.P256() || !key.PublicKey.Equal(cert.PublicKey) {
		t.Errorf("certificate key %T does not match the returned ECDSA P-256 key", cert.PublicKey)
	}
	if cert.SignatureAlgorithm != x509.ECDSAWithSHA256 {
		t.Errorf("signature algorithm = %v, want ECDSA-SHA256", cert.SignatureAlgorithm)
	}
}

func TestFingerprintIsHexSHA256OfDER(t *testing.T) {
	clusterPEM, _ := newCA(t)
	webPEM, _ := newWebCA(t)
	for name, caPEM := range map[string][]byte{"cluster CA": clusterPEM, "web CA": webPEM} {
		fp, err := Fingerprint(caPEM)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(parsePEM(t, caPEM).Raw)
		if want := hex.EncodeToString(sum[:]); fp != want {
			t.Errorf("%s fingerprint = %q, want %q", name, fp, want)
		}
		if parsed := CertFingerprint(parsePEM(t, caPEM)); parsed != fp {
			t.Errorf("%s fingerprint of the parsed certificate = %q, want Fingerprint's, %q", name, parsed, fp)
		}
	}
	if _, err := Fingerprint([]byte("junk")); err == nil {
		t.Error("expected error for non-PEM input")
	}
}

// signer is SignNode or SignWeb, with a CA and a key of the kind it takes.
type signer struct {
	what  string // how its errors name the certificate it signs
	caPEM []byte
	sign  func(id uuid.UUID, hostname string, now time.Time) ([]byte, error)
}

// signers returns SignNode and SignWeb, each with its own CA and key.
func signers(t *testing.T) map[string]signer {
	t.Helper()
	caPEM, caKey := newCA(t)
	nodeKey := newNodeKey(t)
	webCAPEM, webCAKey := newWebCA(t)
	webKey := newECDSAKey(t, elliptic.P256())
	return map[string]signer{
		"SignNode": {"certificate", caPEM, func(id uuid.UUID, hostname string, now time.Time) ([]byte, error) {
			return SignNode(caPEM, caKey, nodeKey.PublicKey(), id, hostname, now)
		}},
		"SignWeb": {"web certificate", webCAPEM, func(id uuid.UUID, hostname string, now time.Time) ([]byte, error) {
			return SignWeb(webCAPEM, webCAKey, &webKey.PublicKey, id, hostname, now)
		}},
	}
}

func TestSignNodeNamesAndLifetime(t *testing.T) {
	caPEM, caKey := newCA(t)
	key := newNodeKey(t)
	id := uuid.New()
	certPEM, err := SignNode(caPEM, caKey, key.PublicKey(), id, "kitchen", epoch)
	if err != nil {
		t.Fatal(err)
	}
	cert := parsePEM(t, certPEM)
	if cert.Subject.CommonName != id.String() {
		t.Errorf("CN = %q, want %s", cert.Subject.CommonName, id)
	}
	wantDNS := []string{"kitchen", "kitchen.local", "homestead.local"}
	if !slices.Equal(cert.DNSNames, wantDNS) {
		t.Errorf("DNS names = %v, want %v", cert.DNSNames, wantDNS)
	}
	if len(cert.IPAddresses) != 0 {
		t.Errorf("unexpected IP addresses %v", cert.IPAddresses)
	}
	if want := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}; !slices.Equal(cert.ExtKeyUsage, want) {
		t.Errorf("ext key usage = %v, want server and client", cert.ExtKeyUsage)
	}
	if !cert.NotBefore.Equal(epoch.Add(-5 * time.Minute)) {
		t.Errorf("NotBefore = %v", cert.NotBefore)
	}
	if !cert.NotAfter.Equal(epoch.Add(CertLifetime)) {
		t.Errorf("NotAfter = %v", cert.NotAfter)
	}
	if cert.SerialNumber.BitLen() < 100 {
		t.Errorf("serial %v is not a random 128-bit number", cert.SerialNumber)
	}
	if got, err := PeerID(cert); err != nil || got != id {
		t.Errorf("PeerID = %v, %v; want %v", got, err, id)
	}
	if !key.PublicKey().Equal(cert.PublicKey) {
		t.Error("certificate carries a different public key")
	}
	if cert.SignatureAlgorithm != x509.MLDSA65 {
		t.Errorf("signature algorithm = %v, want ML-DSA-65", cert.SignatureAlgorithm)
	}
	if err := cert.CheckSignatureFrom(parsePEM(t, caPEM)); err != nil {
		t.Errorf("not signed by the cluster CA: %v", err)
	}
}

func TestSignWebNamesAndLifetime(t *testing.T) {
	caPEM, caKey := newCA(t)
	webCAPEM, webCAKey := newWebCA(t)
	key := newECDSAKey(t, elliptic.P256())
	id := uuid.New()
	certPEM, err := SignWeb(webCAPEM, webCAKey, &key.PublicKey, id, "kitchen", epoch)
	if err != nil {
		t.Fatal(err)
	}
	cert := parsePEM(t, certPEM)
	if want := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}; !slices.Equal(cert.ExtKeyUsage, want) {
		t.Errorf("ext key usage = %v, want server authentication only", cert.ExtKeyUsage)
	}
	if cert.KeyUsage != x509.KeyUsageDigitalSignature || cert.IsCA {
		t.Errorf("key usage %v, CA %v; want a digital-signature leaf", cert.KeyUsage, cert.IsCA)
	}
	if cert.SerialNumber.BitLen() < 100 {
		t.Errorf("serial %v is not a random 128-bit number", cert.SerialNumber)
	}
	if !key.PublicKey.Equal(cert.PublicKey) {
		t.Error("certificate carries a different public key")
	}
	if cert.SignatureAlgorithm != x509.ECDSAWithSHA256 {
		t.Errorf("signature algorithm = %v, want ECDSA-SHA256", cert.SignatureAlgorithm)
	}
	if err := cert.CheckSignatureFrom(parsePEM(t, webCAPEM)); err != nil {
		t.Errorf("not signed by the web CA: %v", err)
	}

	// The same subject, names, and lifetime as the node's certificate.
	nodePEM, err := SignNode(caPEM, caKey, newNodeKey(t).PublicKey(), id, "kitchen", epoch)
	if err != nil {
		t.Fatal(err)
	}
	node := parsePEM(t, nodePEM)
	if cert.Subject.CommonName != id.String() || cert.Subject.String() != node.Subject.String() {
		t.Errorf("subject %q, want the node certificate's %q, the node UUID", cert.Subject, node.Subject)
	}
	if !slices.Equal(cert.DNSNames, node.DNSNames) || len(cert.IPAddresses) != 0 {
		t.Errorf("DNS names %v and IP addresses %v, want the node certificate's %v and none", cert.DNSNames, cert.IPAddresses, node.DNSNames)
	}
	if !cert.NotBefore.Equal(node.NotBefore) || !cert.NotAfter.Equal(node.NotAfter) || !cert.NotAfter.Equal(epoch.Add(CertLifetime)) {
		t.Errorf("valid %v to %v, want the node certificate's %v to %v", cert.NotBefore, cert.NotAfter, node.NotBefore, node.NotAfter)
	}
}

func TestSignNodeRefusesKeyNotMLDSA65(t *testing.T) {
	caPEM, caKey := newCA(t)
	id := uuid.New()
	for _, params := range []mldsa.Parameters{mldsa.MLDSA44(), mldsa.MLDSA87()} {
		_, err := SignNode(caPEM, caKey, newMLDSAKey(t, params).PublicKey(), id, "kitchen", epoch)
		want := "ca: certificate for node " + id.String() + ": its key is " + params.String() + ", want ML-DSA-65"
		if err == nil || err.Error() != want {
			t.Errorf("SignNode with an %v key = %v, want %q", params, err, want)
		}
	}
}

func TestSignWebRefusesKeyNotP256(t *testing.T) {
	webCAPEM, webCAKey := newWebCA(t)
	id := uuid.New()
	_, err := SignWeb(webCAPEM, webCAKey, &newECDSAKey(t, elliptic.P384()).PublicKey, id, "kitchen", epoch)
	want := "ca: web certificate for node " + id.String() + ": its key is ECDSA P-384, want ECDSA P-256"
	if err == nil || err.Error() != want {
		t.Errorf("SignWeb with a P-384 key = %v, want %q", err, want)
	}
}

func TestEachCASignsOnlyItsOwnCertificates(t *testing.T) {
	caPEM, caKey := newCA(t)
	webCAPEM, webCAKey := newWebCA(t)
	id := uuid.New()
	_, err := SignNode(webCAPEM, caKey, newNodeKey(t).PublicKey(), id, "kitchen", epoch)
	if err == nil || !strings.HasPrefix(err.Error(), "ca: cluster CA certificate: ") || !strings.Contains(err.Error(), "ECDSA") {
		t.Errorf("SignNode with the web CA = %v, want it refused as a cluster CA with an ECDSA key", err)
	}
	_, err = SignWeb(caPEM, webCAKey, &newECDSAKey(t, elliptic.P256()).PublicKey, id, "kitchen", epoch)
	if err == nil || !strings.HasPrefix(err.Error(), "ca: sign web certificate for node "+id.String()+": ") {
		t.Errorf("SignWeb with the cluster CA = %v, want the signature refused", err)
	}
}

func TestParseCACertTakesEitherCA(t *testing.T) {
	clusterPEM, _ := newCA(t)
	webPEM, _ := newWebCA(t)
	for name, caPEM := range map[string][]byte{"cluster CA": clusterPEM, "web CA": webPEM} {
		cert, err := ParseCACert(caPEM)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !slices.Equal(cert.Raw, parsePEM(t, caPEM).Raw) {
			t.Errorf("%s: parsed certificate differs from the CA certificate", name)
		}
	}
	if _, err := ParseCACert([]byte("junk")); err == nil || !strings.HasPrefix(err.Error(), "ca: CA certificate: ") {
		t.Errorf("ParseCACert(junk) = %v, want an error about the CA certificate", err)
	}
}

func TestParseCACertRejectsLeaf(t *testing.T) {
	for name, s := range signers(t) {
		leafPEM, err := s.sign(uuid.New(), "kitchen", epoch)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ParseCACert(leafPEM); err == nil || !strings.HasPrefix(err.Error(), "ca: CA certificate: ") || !strings.Contains(err.Error(), "not a CA") {
			t.Errorf("ParseCACert(a certificate from %s) = %v, want it refused as not a CA", name, err)
		}
	}
}

// otherCAs are CA certificates that are not a cluster CA, each with the name
// of its key.
func otherCAs(t *testing.T) map[string]struct {
	pem     []byte
	keyName string
} {
	t.Helper()
	webCAPEM, _ := newWebCA(t)
	return map[string]struct {
		pem     []byte
		keyName string
	}{
		"web CA":       {webCAPEM, "ECDSA"},
		"ML-DSA-44 CA": {selfSignedCA(t, newMLDSAKey(t, mldsa.MLDSA44())), "ML-DSA-44"},
		"ML-DSA-87 CA": {selfSignedCA(t, newMLDSAKey(t, mldsa.MLDSA87())), "ML-DSA-87"},
	}
}

func TestParseClusterCARequiresMLDSA65(t *testing.T) {
	caPEM, _ := newCA(t)
	cert, err := ParseClusterCA(caPEM)
	if err != nil || !slices.Equal(cert.Raw, parsePEM(t, caPEM).Raw) {
		t.Fatalf("ParseClusterCA(cluster CA) = %v; want the CA certificate", err)
	}
	for name, other := range otherCAs(t) {
		_, err := ParseClusterCA(other.pem)
		if err == nil || !strings.HasPrefix(err.Error(), "ca: cluster CA certificate: ") || !strings.Contains(err.Error(), other.keyName) || !strings.Contains(err.Error(), "ML-DSA-65") {
			t.Errorf("ParseClusterCA(%s) = %v, want a cluster CA error naming its %s key and ML-DSA-65", name, err, other.keyName)
		}
	}
}

// A node's id is a UUID in canonical text form, and never the nil UUID.
func TestParseNodeID(t *testing.T) {
	id := uuid.New()
	if got, err := ParseNodeID(id.String()); err != nil || got != id {
		t.Fatalf("ParseNodeID(%s) = %v, %v; want the id", id, got, err)
	}
	for _, bad := range []string{"kitchen", strings.ToUpper(id.String()), "urn:uuid:" + id.String(), uuid.Nil.String()} {
		if got, err := ParseNodeID(bad); err == nil {
			t.Errorf("ParseNodeID(%q) = %v, want an error", bad, got)
		}
	}
}

func TestPeerIDRejectsNonUUIDSubject(t *testing.T) {
	caPEM, _ := newCA(t)
	if _, err := PeerID(parsePEM(t, caPEM)); err == nil {
		t.Error("expected error for a certificate whose CN is not a UUID")
	}
}

// PeerID reads a node's id as ParseNodeID does: a subject that names a UUID
// in any form but the canonical one, or the nil UUID, names no node.
func TestPeerIDTakesOnlyANodeID(t *testing.T) {
	id := uuid.New()
	for _, bad := range []string{strings.ToUpper(id.String()), "urn:uuid:" + id.String(), uuid.Nil.String()} {
		cert := &x509.Certificate{Subject: pkix.Name{CommonName: bad}}
		if got, err := PeerID(cert); err == nil {
			t.Errorf("PeerID of a certificate whose subject is %q = %v, want an error", bad, got)
		}
	}
}

func TestNeedsRenewalAtTwoThirds(t *testing.T) {
	for name, s := range signers(t) {
		certPEM, err := s.sign(uuid.New(), "kitchen", epoch)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			days int
			want bool
		}{{19, false}, {21, true}} {
			got, err := NeedsRenewal(certPEM, epoch.Add(time.Duration(tc.days)*day))
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("%s, day %d: NeedsRenewal = %v, want %v", name, tc.days, got, tc.want)
			}
		}
	}
}

// A certificate names the hostname it was issued for, as SignNode spells it
// or with ".local" or a trailing dot, and no other: a node whose hostname
// changes renews its certificates.
func TestNamesHostname(t *testing.T) {
	for name, s := range signers(t) {
		certPEM, err := s.sign(uuid.New(), "kitchen", epoch)
		if err != nil {
			t.Fatal(err)
		}
		for hostname, want := range map[string]bool{
			"kitchen":       true,
			"kitchen.local": true,
			"kitchen.":      true,
			"pantry":        false,
			"Kitchen":       false,
			"kitchen2":      false,
		} {
			got, err := NamesHostname(certPEM, hostname)
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("%s: NamesHostname(%q) = %v, want %v", name, hostname, got, want)
			}
		}
	}
}

func TestVerifyAcceptsApprovedMember(t *testing.T) {
	caPEM, caKey := newCA(t)
	m := newMember(t, caPEM, caKey, epoch)
	verify := mustVerifier(t, caPEM, m.approved(), at(epoch.Add(day)), false)
	if err := verify([][]byte{m.rawCert}); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyRejectsForeignCA(t *testing.T) {
	caPEM, _ := newCA(t)
	otherPEM, otherKey := newCA(t)
	m := newMember(t, otherPEM, otherKey, epoch)
	verify := mustVerifier(t, caPEM, m.approved(), at(epoch.Add(day)), false)
	err := verify([][]byte{m.rawCert})
	if err == nil {
		t.Fatal("certificate from another CA accepted")
	}
	if !strings.Contains(err.Error(), m.id.String()) {
		t.Errorf("error %q does not name the node", err)
	}
}

func TestVerifyRejectsEmptyAndGarbageInput(t *testing.T) {
	caPEM, caKey := newCA(t)
	m := newMember(t, caPEM, caKey, epoch)
	verify := mustVerifier(t, caPEM, m.approved(), at(epoch), false)
	if err := verify(nil); err == nil {
		t.Error("no certificate accepted")
	}
	if err := verify([][]byte{[]byte("junk")}); err == nil {
		t.Error("garbage certificate accepted")
	}
}

func TestVerifyRejectsExpired(t *testing.T) {
	caPEM, caKey := newCA(t)
	m := newMember(t, caPEM, caKey, epoch)
	verify := mustVerifier(t, caPEM, m.approved(), at(epoch.Add(31*day)), false)
	err := verify([][]byte{m.rawCert})
	if !errors.Is(err, ErrExpired) {
		t.Fatalf("err = %v, want ErrExpired", err)
	}
	if !strings.Contains(err.Error(), m.id.String()) {
		t.Errorf("error %q does not name the node", err)
	}
}

func TestVerifyAllowsExpiredWhenAllowed(t *testing.T) {
	caPEM, caKey := newCA(t)
	m := newMember(t, caPEM, caKey, epoch)
	verify := mustVerifier(t, caPEM, m.approved(), at(epoch.Add(400*day)), true)
	if err := verify([][]byte{m.rawCert}); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyRejectsNotYetValidEvenWhenExpiryAllowed(t *testing.T) {
	caPEM, caKey := newCA(t)
	m := newMember(t, caPEM, caKey, epoch.Add(2*day)) // the CA is valid throughout
	verify := mustVerifier(t, caPEM, m.approved(), at(epoch.Add(day)), true)
	err := verify([][]byte{m.rawCert})
	var invalid x509.CertificateInvalidError
	if !errors.As(err, &invalid) || invalid.Reason != x509.Expired || invalid.Cert.Subject.CommonName != m.id.String() {
		t.Fatalf("err = %v, want the leaf rejected as outside its validity period", err)
	}
}

func TestVerifyAllowExpiredStillChecksSignature(t *testing.T) {
	caPEM, _ := newCA(t)
	otherPEM, otherKey := newCA(t)
	m := newMember(t, otherPEM, otherKey, epoch)
	verify := mustVerifier(t, caPEM, m.approved(), at(epoch.Add(400*day)), true)
	if err := verify([][]byte{m.rawCert}); err == nil {
		t.Fatal("expired certificate from foreign CA accepted")
	}
}

// expiryCases verify at a time within the certificate's life, and long after
// it both with and without the expiry excuse. Membership is decided before
// expiry, so an expired certificate gets the membership verdict either way.
var expiryCases = []struct {
	name         string
	now          time.Time
	allowExpired bool
}{
	{"valid", epoch.Add(day), false},
	{"expired but allowed", epoch.Add(400 * day), true},
	{"expired", epoch.Add(400 * day), false},
}

// peerCheckErrors are the errors with which VerifyChain and VerifyPeer reject
// a certificate.
var peerCheckErrors = []error{ErrNotNodeKey, ErrNotNodeSignature, ErrRemoved, ErrNotMember, ErrKeyMismatch, ErrExpired}

// wantOnlyPeerCheckError fails the test unless err is want, and no other of
// peerCheckErrors, and names node id.
func wantOnlyPeerCheckError(t *testing.T, err, want error, id uuid.UUID) {
	t.Helper()
	for _, sentinel := range peerCheckErrors {
		if errors.Is(err, sentinel) != (sentinel == want) {
			t.Fatalf("err = %v, want %v and no other peer-check error", err, want)
		}
	}
	if !strings.Contains(err.Error(), id.String()) {
		t.Errorf("error %q does not name the node", err)
	}
}

func TestVerifyRejectsNodesNotApproved(t *testing.T) {
	// Only a removed record means removed: a peer may have no record of a node
	// that is a member, because its member list is behind.
	for _, record := range []struct {
		name   string
		lookup func(member) MemberLookup
		want   error
	}{
		{"removed record", func(m member) MemberLookup { return m.lookup(Removed()) }, ErrRemoved},
		// A member list that finds no record gives the zero Membership.
		{"no record", func(member) MemberLookup { return func(uuid.UUID) Membership { return Membership{} } }, ErrNotMember},
	} {
		for _, tc := range expiryCases {
			t.Run(record.name+"/"+tc.name, func(t *testing.T) {
				caPEM, caKey := newCA(t)
				m := newMember(t, caPEM, caKey, epoch)
				verify := mustVerifier(t, caPEM, record.lookup(m), at(tc.now), tc.allowExpired)
				wantOnlyPeerCheckError(t, verify([][]byte{m.rawCert}), record.want, m.id)
			})
		}
	}
}

func TestVerifyChainIgnoresMembershipAndExpiry(t *testing.T) {
	caPEM, caKey := newCA(t)
	m := newMember(t, caPEM, caKey, epoch) // and no member list at all
	chain, err := VerifyChain(caPEM, at(epoch.Add(400*day)))
	if err != nil {
		t.Fatal(err)
	}
	id, leaf, err := chain([][]byte{m.rawCert})
	if err != nil {
		t.Fatalf("expired certificate of an unknown node: %v, want it accepted", err)
	}
	if id != m.id || !slices.Equal(leaf.Raw, m.rawCert) {
		t.Errorf("VerifyChain = %v and a different leaf, want %v and the presented one", id, m.id)
	}
}

// VerifyServer is VerifyChain's checks and expiry, with no member list: what
// a client that is not a node can check of a node it calls.
func TestVerifyServer(t *testing.T) {
	caPEM, caKey := newCA(t)
	otherPEM, otherKey := newCA(t)
	for _, tc := range []struct {
		name   string
		issuer []byte
		key    *mldsa.PrivateKey
		issued time.Time
		now    time.Time
		want   func(t *testing.T, err error, m member)
	}{
		{"valid, of a node no member list knows", caPEM, caKey, epoch, epoch.Add(day), func(t *testing.T, err error, _ member) {
			if err != nil {
				t.Fatalf("err = %v, want it accepted", err)
			}
		}},
		{"expired", caPEM, caKey, epoch, epoch.Add(31 * day), func(t *testing.T, err error, m member) {
			wantOnlyPeerCheckError(t, err, ErrExpired, m.id)
		}},
		{"not yet valid", caPEM, caKey, epoch.Add(2 * day), epoch.Add(day), func(t *testing.T, err error, m member) {
			var invalid x509.CertificateInvalidError
			if !errors.As(err, &invalid) || invalid.Reason != x509.Expired || !strings.Contains(err.Error(), m.id.String()) {
				t.Fatalf("err = %v, want the leaf rejected as outside its validity period", err)
			}
		}},
		{"of another cluster", otherPEM, otherKey, epoch, epoch.Add(day), func(t *testing.T, err error, m member) {
			var unknown x509.UnknownAuthorityError
			if !errors.As(err, &unknown) || !strings.Contains(err.Error(), m.id.String()) {
				t.Fatalf("err = %v, want an unknown-authority rejection naming the node", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMember(t, tc.issuer, tc.key, tc.issued)
			tc.want(t, mustServerVerifier(t, caPEM, at(tc.now))([][]byte{m.rawCert}), m)
		})
	}
}

func TestVerifyChainRejectsForeignCA(t *testing.T) {
	caPEM, _ := newCA(t)
	otherPEM, otherKey := newCA(t)
	m := newMember(t, otherPEM, otherKey, epoch)
	chain, err := VerifyChain(caPEM, at(epoch.Add(day)))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = chain([][]byte{m.rawCert})
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) || !strings.Contains(err.Error(), m.id.String()) {
		t.Fatalf("err = %v, want an unknown-authority rejection naming the node", err)
	}
}

func TestVerifyRejectsWrongPublicKey(t *testing.T) {
	for _, tc := range expiryCases {
		t.Run(tc.name, func(t *testing.T) {
			caPEM, caKey := newCA(t)
			genuine := newMember(t, caPEM, caKey, epoch)
			// A genuine CA signature over the member's UUID, but someone else's key.
			certPEM, err := SignNode(caPEM, caKey, newNodeKey(t).PublicKey(), genuine.id, "kitchen", epoch)
			if err != nil {
				t.Fatal(err)
			}
			verify := mustVerifier(t, caPEM, genuine.approved(), at(tc.now), tc.allowExpired)
			wantOnlyPeerCheckError(t, verify([][]byte{parsePEM(t, certPEM).Raw}), ErrKeyMismatch, genuine.id)
		})
	}
}

func TestVerifyRejectsWebCertificateOfApprovedMember(t *testing.T) {
	caPEM, caKey := newCA(t)
	webCAPEM, webCAKey := newWebCA(t)
	m := newMember(t, caPEM, caKey, epoch)
	webKey := newECDSAKey(t, elliptic.P256())
	webPEM, err := SignWeb(webCAPEM, webCAKey, &webKey.PublicKey, m.id, "kitchen", epoch)
	if err != nil {
		t.Fatal(err)
	}
	web := parsePEM(t, webPEM).Raw
	// Not even a member list that records the web key for the node makes the
	// web certificate a node identity.
	for name, lookup := range map[string]MemberLookup{
		"node key recorded": m.approved(),
		"web key recorded":  m.lookup(Approved(publicKeyDER(t, &webKey.PublicKey))),
	} {
		for verifier, verify := range verifiers(t, caPEM, lookup, at(epoch.Add(day))) {
			t.Run(name+"/"+verifier, func(t *testing.T) {
				err := verify([][]byte{web})
				wantOnlyPeerCheckError(t, err, ErrNotNodeKey, m.id)
				if !strings.Contains(err.Error(), "ECDSA") {
					t.Errorf("error %q does not name the certificate's ECDSA key", err)
				}
			})
		}
	}
}

// bothUsages are the extended key usages of a node certificate.
var bothUsages = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}

// issueLeaf issues a certificate for id, carrying pub and the given extended
// key usages, signed by the CA certificate parentPEM with parentKey. It
// bypasses SignNode and SignWeb, which allow only what they are for.
func issueLeaf(t *testing.T, parentPEM []byte, parentKey crypto.Signer, pub any, id uuid.UUID, usages []x509.ExtKeyUsage) []byte {
	t.Helper()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: id.String()},
		NotBefore:    epoch,
		NotAfter:     epoch.Add(CertLifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  usages,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parsePEM(t, parentPEM), pub, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func TestVerifyRejectsLeafWithoutMLDSA65Key(t *testing.T) {
	caPEM, caKey := newCA(t)
	webCAPEM, webCAKey := newWebCA(t)
	for _, tc := range []struct {
		name      string
		parentPEM []byte
		parentKey crypto.Signer
		pub       any
		keyName   string
	}{
		// The cluster CA's own signature chains, but an ECDSA key is no node identity.
		{"ECDSA from the cluster CA", caPEM, caKey, &newECDSAKey(t, elliptic.P256()).PublicKey, "ECDSA"},
		{"ECDSA from an ECDSA CA", webCAPEM, webCAKey, &newECDSAKey(t, elliptic.P256()).PublicKey, "ECDSA"},
		{"ML-DSA-44 from the cluster CA", caPEM, caKey, newMLDSAKey(t, mldsa.MLDSA44()).PublicKey(), "ML-DSA-44"},
		{"ML-DSA-87 from the cluster CA", caPEM, caKey, newMLDSAKey(t, mldsa.MLDSA87()).PublicKey(), "ML-DSA-87"},
	} {
		id := uuid.New()
		raw := issueLeaf(t, tc.parentPEM, tc.parentKey, tc.pub, id, bothUsages)
		// The member list records the leaf's own key, so only its kind is wrong.
		approve := func(uuid.UUID) Membership { return Approved(publicKeyDER(t, tc.pub)) }
		for verifier, verify := range verifiers(t, caPEM, approve, at(epoch.Add(day))) {
			t.Run(tc.name+"/"+verifier, func(t *testing.T) {
				err := verify([][]byte{raw})
				wantOnlyPeerCheckError(t, err, ErrNotNodeKey, id)
				if !strings.Contains(err.Error(), "its key is "+tc.keyName) {
					t.Errorf("error %q does not name the certificate's %s key", err, tc.keyName)
				}
			})
		}
	}
}

func TestVerifyRejectsLeafNotSignedWithMLDSA65(t *testing.T) {
	caPEM, _ := newCA(t)
	webCAPEM, webCAKey := newWebCA(t)
	ca44Key := newMLDSAKey(t, mldsa.MLDSA44())
	for _, tc := range []struct {
		name          string
		parentPEM     []byte
		parentKey     crypto.Signer
		signatureName string
	}{
		{"ECDSA CA", webCAPEM, webCAKey, "ECDSA-SHA256"},
		{"ML-DSA-44 CA", selfSignedCA(t, ca44Key), ca44Key, "ML-DSA-44"},
	} {
		id := uuid.New()
		key := newNodeKey(t)
		raw := issueLeaf(t, tc.parentPEM, tc.parentKey, key.PublicKey(), id, bothUsages)
		approve := func(uuid.UUID) Membership { return Approved(publicKeyDER(t, key.PublicKey())) }
		for verifier, verify := range verifiers(t, caPEM, approve, at(epoch.Add(day))) {
			t.Run(tc.name+"/"+verifier, func(t *testing.T) {
				err := verify([][]byte{raw})
				wantOnlyPeerCheckError(t, err, ErrNotNodeSignature, id)
				if !strings.Contains(err.Error(), "signed with "+tc.signatureName) {
					t.Errorf("error %q does not name the %s signature", err, tc.signatureName)
				}
			})
		}
	}
}

func TestVerifyRejectsUnusableCAAtConstruction(t *testing.T) {
	caPEM, caKey := newCA(t)
	other := newMember(t, caPEM, caKey, epoch)
	inputs := map[string]struct {
		pem  []byte
		says []string // what the error must say besides naming the cluster CA
	}{
		"not PEM":  {[]byte("junk"), nil},
		"bad DER":  {pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("junk")}), nil},
		"not a CA": {pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: other.rawCert}), []string{"not a CA"}},
	}
	for name, ca := range otherCAs(t) {
		inputs[name] = struct {
			pem  []byte
			says []string
		}{ca.pem, []string{ca.keyName, "ML-DSA-65"}}
	}
	for name, input := range inputs {
		t.Run(name, func(t *testing.T) {
			wantRefused := func(constructor string, err error) {
				t.Helper()
				if err == nil || !strings.HasPrefix(err.Error(), "ca: cluster CA certificate: ") {
					t.Fatalf("%s = %v; want a construction error about the cluster CA certificate", constructor, err)
				}
				for _, part := range input.says {
					if !strings.Contains(err.Error(), part) {
						t.Errorf("%s = %v; want it to say %q", constructor, err, part)
					}
				}
			}
			chain, err := VerifyChain(input.pem, at(epoch))
			if chain != nil {
				t.Error("VerifyChain returned a check")
			}
			wantRefused("VerifyChain", err)
			verify, err := VerifyPeer(input.pem, other.approved(), at(epoch), false)
			if verify != nil {
				t.Error("VerifyPeer returned a check")
			}
			wantRefused("VerifyPeer", err)
			verify, err = VerifyServer(input.pem, at(epoch))
			if verify != nil {
				t.Error("VerifyServer returned a check")
			}
			wantRefused("VerifyServer", err)
		})
	}
}

// certInput is one exported function that parses a PEM certificate.
type certInput struct {
	prefix string                     // how its errors begin
	valid  []byte                     // a certificate it accepts
	parse  func(certPEM []byte) error // calls it with certPEM in place of valid
}

// certInputs returns every exported function that parses a PEM certificate.
func certInputs(t *testing.T) map[string]certInput {
	t.Helper()
	caPEM, caKey := newCA(t)
	webCAPEM, webCAKey := newWebCA(t)
	key := newNodeKey(t)
	webKey := newECDSAKey(t, elliptic.P256())
	nodePEM, err := SignNode(caPEM, caKey, key.PublicKey(), uuid.New(), "kitchen", epoch)
	if err != nil {
		t.Fatal(err)
	}
	m := newMember(t, caPEM, caKey, epoch)
	return map[string]certInput{
		"Fingerprint": {"ca: fingerprint: ", caPEM, func(certPEM []byte) error {
			_, err := Fingerprint(certPEM)
			return err
		}},
		"ParseCACert": {"ca: CA certificate: ", caPEM, func(certPEM []byte) error {
			_, err := ParseCACert(certPEM)
			return err
		}},
		"ParseClusterCA": {"ca: cluster CA certificate: ", caPEM, func(certPEM []byte) error {
			_, err := ParseClusterCA(certPEM)
			return err
		}},
		"SignNode": {"ca: cluster CA certificate: ", caPEM, func(certPEM []byte) error {
			_, err := SignNode(certPEM, caKey, key.PublicKey(), uuid.New(), "kitchen", epoch)
			return err
		}},
		"SignWeb": {"ca: web CA certificate: ", webCAPEM, func(certPEM []byte) error {
			_, err := SignWeb(certPEM, webCAKey, &webKey.PublicKey, uuid.New(), "kitchen", epoch)
			return err
		}},
		"NeedsRenewal": {"ca: certificate: ", nodePEM, func(certPEM []byte) error {
			_, err := NeedsRenewal(certPEM, epoch)
			return err
		}},
		"NamesHostname": {"ca: certificate: ", nodePEM, func(certPEM []byte) error {
			_, err := NamesHostname(certPEM, "kitchen")
			return err
		}},
		"VerifyChain": {"ca: cluster CA certificate: ", caPEM, func(certPEM []byte) error {
			chain, err := VerifyChain(certPEM, at(epoch.Add(day)))
			if err != nil {
				return err
			}
			_, _, err = chain([][]byte{m.rawCert})
			return err
		}},
		"VerifyPeer": {"ca: cluster CA certificate: ", caPEM, func(certPEM []byte) error {
			verify, err := VerifyPeer(certPEM, m.approved(), at(epoch.Add(day)), false)
			if err != nil {
				return err
			}
			return verify([][]byte{m.rawCert})
		}},
		"VerifyServer": {"ca: cluster CA certificate: ", caPEM, func(certPEM []byte) error {
			verify, err := VerifyServer(certPEM, at(epoch.Add(day)))
			if err != nil {
				return err
			}
			return verify([][]byte{m.rawCert})
		}},
	}
}

func TestCertificateInputRejectsSurroundingData(t *testing.T) {
	caPEM, caKey := newCA(t)
	otherBlock := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: newMember(t, caPEM, caKey, epoch).rawCert})
	// pem.Decode skips a block it cannot parse, such as one that is not base64.
	unparsableBlock := []byte("-----BEGIN CERTIFICATE-----\n%%%%\n-----END CERTIFICATE-----\n")
	for name, in := range certInputs(t) {
		for surrounding, input := range map[string][]byte{
			"leading junk":             append([]byte("junk\n"), in.valid...),
			"leading unparsable block": append(slices.Clone(unparsableBlock), in.valid...),
			"trailing junk":            append(slices.Clone(in.valid), "junk"...),
			"trailing block":           append(slices.Clone(in.valid), otherBlock...),
		} {
			t.Run(name+"/"+surrounding, func(t *testing.T) {
				err := in.parse(input)
				if err == nil || !strings.HasPrefix(err.Error(), in.prefix) || !strings.Contains(err.Error(), "unexpected data") {
					t.Fatalf("%s = %v, want an error beginning %q about unexpected data", name, err, in.prefix)
				}
			})
		}
	}
}

func TestCertificateInputAllowsSurroundingWhitespace(t *testing.T) {
	for name, in := range certInputs(t) {
		if err := in.parse(append(append([]byte(" \t\n"), in.valid...), "\n\n"...)); err != nil {
			t.Errorf("%s with surrounding whitespace: %v", name, err)
		}
	}
}

func TestVerifyAllowExpiredStillRejectsExpiredCA(t *testing.T) {
	caPEM, caKey := newCA(t)
	m := newMember(t, caPEM, caKey, epoch)
	caExpiry := parsePEM(t, caPEM).NotAfter
	verify := mustVerifier(t, caPEM, m.approved(), at(caExpiry.Add(day)), true)
	err := verify([][]byte{m.rawCert})
	if err == nil || !strings.Contains(err.Error(), "cluster CA certificate expired") || !strings.Contains(err.Error(), m.id.String()) {
		t.Fatalf("err = %v, want a rejection naming the node because the cluster CA has expired", err)
	}
}

func TestVerifyRequiresServerAndClientAuth(t *testing.T) {
	caPEM, caKey := newCA(t)
	id := uuid.New()
	approve := func(uuid.UUID) Membership { return Approved(nil) } // usage is checked before membership
	verify := mustVerifier(t, caPEM, approve, at(epoch.Add(day)), false)
	for name, usages := range map[string][]x509.ExtKeyUsage{
		"server only": {x509.ExtKeyUsageServerAuth},
		"client only": {x509.ExtKeyUsageClientAuth},
		"any":         {x509.ExtKeyUsageAny},
		"none":        nil,
	} {
		t.Run(name, func(t *testing.T) {
			err := verify([][]byte{issueLeaf(t, caPEM, caKey, newNodeKey(t).PublicKey(), id, usages)})
			if err == nil || !strings.Contains(err.Error(), id.String()) || !strings.Contains(err.Error(), "key usage") {
				t.Fatalf("err = %v, want a key-usage rejection naming %s", err, id)
			}
		})
	}
}

func TestSignRejectsEmptyHostname(t *testing.T) {
	id := uuid.New()
	for name, s := range signers(t) {
		for _, hostname := range []string{"", ".", ".local", ".LOCAL", ".local."} {
			_, err := s.sign(id, hostname, epoch)
			want := `ca: ` + s.what + ` for node ` + id.String() + `: hostname "` + hostname + `" is empty after removing any trailing dot and ".local" suffix`
			if err == nil || err.Error() != want {
				t.Errorf("%s(%q) = %v, want %q", name, hostname, err, want)
			}
		}
	}
}

func TestSignStripsOneLocalSuffix(t *testing.T) {
	for name, s := range signers(t) {
		for hostname, want := range map[string][]string{
			"kitchen":             {"kitchen", "kitchen.local", "homestead.local"},
			"kitchen.":            {"kitchen", "kitchen.local", "homestead.local"},
			"kitchen.local":       {"kitchen", "kitchen.local", "homestead.local"},
			"kitchen.local.":      {"kitchen", "kitchen.local", "homestead.local"},
			"Kitchen.LOCAL":       {"Kitchen", "Kitchen.local", "homestead.local"},
			"kitchen.local.local": {"kitchen.local", "kitchen.local.local", "homestead.local"},
			"x.local":             {"x", "x.local", "homestead.local"},
		} {
			certPEM, err := s.sign(uuid.New(), hostname, epoch)
			if err != nil {
				t.Fatalf("%s(%q): %v", name, hostname, err)
			}
			if got := parsePEM(t, certPEM).DNSNames; !slices.Equal(got, want) {
				t.Errorf("%s(%q) DNS names = %v, want %v", name, hostname, got, want)
			}
		}
	}
}

func TestCheckLabel(t *testing.T) {
	for _, label := range []string{"a", "kitchen", "nuc-office", "Kitchen2", "0", strings.Repeat("a", 63)} {
		if err := CheckLabel(label); err != nil {
			t.Errorf("CheckLabel(%q) = %v, want nil", label, err)
		}
	}
	for label, says := range map[string]string{
		"":                      "not 1 to 63 characters long",
		strings.Repeat("a", 64): "not 1 to 63 characters long",
		"-kitchen":              "inner hyphens",
		"kitchen-":              "inner hyphens",
		"kitchen.local":         "inner hyphens",
		"my mac":                "inner hyphens",
		"küche":                 "inner hyphens",
	} {
		if err := CheckLabel(label); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("CheckLabel(%q) = %v, want an error saying %q", label, err, says)
		}
	}
}

func TestHostnameLabel(t *testing.T) {
	for hostname, want := range map[string]string{
		"kitchen":           "kitchen",
		"kitchen.":          "kitchen",
		"kitchen.local":     "kitchen",
		"Kitchen.LOCAL.":    "Kitchen",
		"MacBook-Pro.local": "MacBook-Pro",
	} {
		if got, err := HostnameLabel(hostname); err != nil || got != want {
			t.Errorf("HostnameLabel(%q) = %q, %v; want %q", hostname, got, err, want)
		}
	}
	for _, hostname := range []string{"", ".local", "nas.example.com", "my mac.local", "-nas"} {
		_, err := HostnameLabel(hostname)
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%q", hostname)) {
			t.Errorf("HostnameLabel(%q) = %v, want an error naming the hostname", hostname, err)
		}
	}
}
