package ca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

var epoch = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

const day = 24 * time.Hour

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func newCA(t *testing.T) ([]byte, *ecdsa.PrivateKey) {
	t.Helper()
	certPEM, key, err := Create(epoch)
	if err != nil {
		t.Fatal(err)
	}
	return certPEM, key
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

func publicKeyDER(t *testing.T, pub *ecdsa.PublicKey) []byte {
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

func newMember(t *testing.T, caPEM []byte, caKey *ecdsa.PrivateKey, now time.Time) member {
	t.Helper()
	key := newKey(t)
	id := uuid.New()
	certPEM, err := SignNode(caPEM, caKey, &key.PublicKey, id, "kitchen", now)
	if err != nil {
		t.Fatal(err)
	}
	return member{id: id, rawCert: parsePEM(t, certPEM).Raw, pubDER: publicKeyDER(t, &key.PublicKey)}
}

func (m member) lookup(approved bool) MemberLookup {
	return func(id uuid.UUID) ([]byte, bool) {
		if id != m.id {
			return nil, false
		}
		return m.pubDER, approved
	}
}

func at(t time.Time) func() time.Time { return func() time.Time { return t } }

func TestCreateIsTenYearSelfSignedCA(t *testing.T) {
	caPEM, key := newCA(t)
	cert := parsePEM(t, caPEM)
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
	if !key.PublicKey.Equal(cert.PublicKey) {
		t.Error("returned key does not match certificate")
	}
}

func TestFingerprintIsHexSHA256OfDER(t *testing.T) {
	caPEM, _ := newCA(t)
	fp, err := Fingerprint(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	if len(fp) != 64 {
		t.Fatalf("fingerprint %q is not 64 hex characters", fp)
	}
	again, _ := Fingerprint(caPEM)
	if fp != again {
		t.Error("fingerprint not stable")
	}
	if _, err := Fingerprint([]byte("junk")); err == nil {
		t.Error("expected error for non-PEM input")
	}
}

func TestSignNodeNamesAndLifetime(t *testing.T) {
	caPEM, caKey := newCA(t)
	key := newKey(t)
	id := uuid.New()
	certPEM, err := SignNode(caPEM, caKey, &key.PublicKey, id, "kitchen", epoch)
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
	if !slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageServerAuth) || !slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
		t.Errorf("ext key usage = %v, want server and client", cert.ExtKeyUsage)
	}
	if !cert.NotBefore.Equal(epoch.Add(-5 * time.Minute)) {
		t.Errorf("NotBefore = %v", cert.NotBefore)
	}
	if !cert.NotAfter.Equal(epoch.Add(NodeCertLifetime)) {
		t.Errorf("NotAfter = %v", cert.NotAfter)
	}
	if cert.SerialNumber.BitLen() < 100 {
		t.Errorf("serial %v is not a random 128-bit number", cert.SerialNumber)
	}
	if got, err := PeerID(cert); err != nil || got != id {
		t.Errorf("PeerID = %v, %v; want %v", got, err, id)
	}
	if !key.PublicKey.Equal(cert.PublicKey) {
		t.Error("certificate carries a different public key")
	}
}

func TestPeerIDRejectsNonUUIDSubject(t *testing.T) {
	caPEM, _ := newCA(t)
	if _, err := PeerID(parsePEM(t, caPEM)); err == nil {
		t.Error("expected error for a certificate whose CN is not a UUID")
	}
}

func TestNeedsRenewalAtTwoThirds(t *testing.T) {
	caPEM, caKey := newCA(t)
	key := newKey(t)
	certPEM, err := SignNode(caPEM, caKey, &key.PublicKey, uuid.New(), "kitchen", epoch)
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
			t.Errorf("day %d: NeedsRenewal = %v, want %v", tc.days, got, tc.want)
		}
	}
}

func TestVerifyAcceptsApprovedMember(t *testing.T) {
	caPEM, caKey := newCA(t)
	m := newMember(t, caPEM, caKey, epoch)
	verify := VerifyPeer(caPEM, m.lookup(true), at(epoch.Add(day)), false)
	if err := verify([][]byte{m.rawCert}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyRejectsForeignCA(t *testing.T) {
	caPEM, _ := newCA(t)
	otherPEM, otherKey := newCA(t)
	m := newMember(t, otherPEM, otherKey, epoch)
	verify := VerifyPeer(caPEM, m.lookup(true), at(epoch.Add(day)), false)
	if err := verify([][]byte{m.rawCert}, nil); err == nil {
		t.Fatal("certificate from another CA accepted")
	}
}

func TestVerifyRejectsEmptyAndGarbageInput(t *testing.T) {
	caPEM, caKey := newCA(t)
	m := newMember(t, caPEM, caKey, epoch)
	verify := VerifyPeer(caPEM, m.lookup(true), at(epoch), false)
	if err := verify(nil, nil); err == nil {
		t.Error("no certificate accepted")
	}
	if err := verify([][]byte{[]byte("junk")}, nil); err == nil {
		t.Error("garbage certificate accepted")
	}
}

func TestVerifyRejectsExpired(t *testing.T) {
	caPEM, caKey := newCA(t)
	m := newMember(t, caPEM, caKey, epoch)
	verify := VerifyPeer(caPEM, m.lookup(true), at(epoch.Add(31*day)), false)
	if err := verify([][]byte{m.rawCert}, nil); err == nil {
		t.Fatal("expired certificate accepted")
	}
}

func TestVerifyAllowsExpiredWhenAllowed(t *testing.T) {
	caPEM, caKey := newCA(t)
	m := newMember(t, caPEM, caKey, epoch)
	verify := VerifyPeer(caPEM, m.lookup(true), at(epoch.Add(400*day)), true)
	if err := verify([][]byte{m.rawCert}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyRejectsNotYetValidEvenWhenExpiryAllowed(t *testing.T) {
	caPEM, caKey := newCA(t)
	m := newMember(t, caPEM, caKey, epoch)
	verify := VerifyPeer(caPEM, m.lookup(true), at(epoch.Add(-time.Hour)), true)
	if err := verify([][]byte{m.rawCert}, nil); err == nil {
		t.Fatal("not-yet-valid certificate accepted")
	}
}

func TestVerifyAllowExpiredStillChecksSignature(t *testing.T) {
	caPEM, _ := newCA(t)
	otherPEM, otherKey := newCA(t)
	m := newMember(t, otherPEM, otherKey, epoch)
	verify := VerifyPeer(caPEM, m.lookup(true), at(epoch.Add(400*day)), true)
	if err := verify([][]byte{m.rawCert}, nil); err == nil {
		t.Fatal("expired certificate from foreign CA accepted")
	}
}

func TestVerifyRejectsNotApproved(t *testing.T) {
	caPEM, caKey := newCA(t)
	m := newMember(t, caPEM, caKey, epoch)
	verify := VerifyPeer(caPEM, m.lookup(false), at(epoch.Add(day)), false)
	err := verify([][]byte{m.rawCert}, nil)
	if !errors.Is(err, ErrRemoved) {
		t.Fatalf("err = %v, want ErrRemoved", err)
	}
	if !strings.Contains(err.Error(), m.id.String()) {
		t.Errorf("error %q does not name the node", err)
	}
}

func TestVerifyRejectsUnknownNode(t *testing.T) {
	caPEM, caKey := newCA(t)
	m := newMember(t, caPEM, caKey, epoch)
	nobody := func(uuid.UUID) ([]byte, bool) { return nil, false }
	verify := VerifyPeer(caPEM, nobody, at(epoch.Add(day)), false)
	if err := verify([][]byte{m.rawCert}, nil); !errors.Is(err, ErrRemoved) {
		t.Fatalf("err = %v, want ErrRemoved", err)
	}
}

func TestVerifyRejectsWrongPublicKey(t *testing.T) {
	caPEM, caKey := newCA(t)
	real := newMember(t, caPEM, caKey, epoch)
	// A genuine CA signature over the member's UUID, but someone else's key.
	impostorKey := newKey(t)
	certPEM, err := SignNode(caPEM, caKey, &impostorKey.PublicKey, real.id, "kitchen", epoch)
	if err != nil {
		t.Fatal(err)
	}
	raw := parsePEM(t, certPEM).Raw
	verify := VerifyPeer(caPEM, real.lookup(true), at(epoch.Add(day)), false)
	err = verify([][]byte{raw}, nil)
	if err == nil {
		t.Fatal("certificate with a different public key accepted")
	}
	if errors.Is(err, ErrRemoved) {
		t.Error("wrong key must be a distinct error from ErrRemoved")
	}
	if !strings.Contains(err.Error(), real.id.String()) {
		t.Errorf("error %q does not name the node", err)
	}
}
