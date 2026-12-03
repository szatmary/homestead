package ca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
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
	sum := sha256.Sum256(parsePEM(t, caPEM).Raw)
	if want := hex.EncodeToString(sum[:]); fp != want {
		t.Fatalf("fingerprint = %q, want %q", fp, want)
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

func TestParseCACert(t *testing.T) {
	caPEM, _ := newCA(t)
	cert, err := ParseCACert(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cert.Raw, parsePEM(t, caPEM).Raw) {
		t.Error("parsed certificate differs from the CA certificate")
	}
	if _, err := ParseCACert([]byte("junk")); err == nil || !strings.HasPrefix(err.Error(), "ca: cluster CA certificate: ") {
		t.Errorf("ParseCACert(junk) = %v, want an error about the cluster CA certificate", err)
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

// peerCheckErrors are the errors VerifyPeer reports for a certificate from the
// cluster CA.
var peerCheckErrors = []error{ErrRemoved, ErrNotMember, ErrKeyMismatch, ErrExpired}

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
		{"pending record", func(m member) MemberLookup { return m.lookup(NotMember()) }, ErrNotMember},
	} {
		for _, tc := range expiryCases {
			t.Run(record.name+"/"+tc.name, func(t *testing.T) {
				caPEM, caKey := newCA(t)
				m := newMember(t, caPEM, caKey, epoch)
				verify := mustVerifier(t, caPEM, record.lookup(m), at(tc.now), tc.allowExpired)
				err := verify([][]byte{m.rawCert})
				for _, sentinel := range peerCheckErrors {
					if errors.Is(err, sentinel) != (sentinel == record.want) {
						t.Fatalf("err = %v, want %v and no other peer-check error", err, record.want)
					}
				}
				if err == nil || !strings.Contains(err.Error(), m.id.String()) {
					t.Errorf("error %v does not name the node", err)
				}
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
			impostorKey := newKey(t)
			certPEM, err := SignNode(caPEM, caKey, &impostorKey.PublicKey, genuine.id, "kitchen", epoch)
			if err != nil {
				t.Fatal(err)
			}
			verify := mustVerifier(t, caPEM, genuine.approved(), at(tc.now), tc.allowExpired)
			err = verify([][]byte{parsePEM(t, certPEM).Raw})
			for _, sentinel := range peerCheckErrors {
				if errors.Is(err, sentinel) != (sentinel == ErrKeyMismatch) {
					t.Fatalf("err = %v, want ErrKeyMismatch and no other peer-check error", err)
				}
			}
			if !strings.Contains(err.Error(), genuine.id.String()) {
				t.Errorf("error %q does not name the node", err)
			}
		})
	}
}

func TestVerifyPeerRejectsUnusableCAAtConstruction(t *testing.T) {
	caPEM, caKey := newCA(t)
	other := newMember(t, caPEM, caKey, epoch)
	for name, input := range map[string][]byte{
		"not PEM": []byte("junk"),
		"bad DER": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("junk")}),
	} {
		t.Run(name, func(t *testing.T) {
			verify, err := VerifyPeer(input, other.approved(), at(epoch), false)
			if err == nil || verify != nil || !strings.HasPrefix(err.Error(), "ca: cluster CA certificate: ") {
				t.Fatalf("VerifyPeer = %v; want a construction error about the cluster CA certificate", err)
			}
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
	key := newKey(t)
	nodePEM, err := SignNode(caPEM, caKey, &key.PublicKey, uuid.New(), "kitchen", epoch)
	if err != nil {
		t.Fatal(err)
	}
	m := newMember(t, caPEM, caKey, epoch)
	return map[string]certInput{
		"Fingerprint": {"ca: fingerprint: ", caPEM, func(certPEM []byte) error {
			_, err := Fingerprint(certPEM)
			return err
		}},
		"ParseCACert": {"ca: cluster CA certificate: ", caPEM, func(certPEM []byte) error {
			_, err := ParseCACert(certPEM)
			return err
		}},
		"SignNode": {"ca: cluster CA certificate: ", caPEM, func(certPEM []byte) error {
			_, err := SignNode(certPEM, caKey, &key.PublicKey, uuid.New(), "kitchen", epoch)
			return err
		}},
		"NeedsRenewal": {"ca: node certificate: ", nodePEM, func(certPEM []byte) error {
			_, err := NeedsRenewal(certPEM, epoch)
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

// signLeaf issues a certificate for id with the given extended key usages,
// bypassing SignNode, which always sets both.
func signLeaf(t *testing.T, caPEM []byte, caKey *ecdsa.PrivateKey, id uuid.UUID, usages []x509.ExtKeyUsage) []byte {
	t.Helper()
	key := newKey(t)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: id.String()},
		NotBefore:    epoch,
		NotAfter:     epoch.Add(NodeCertLifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  usages,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parsePEM(t, caPEM), &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return der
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
			err := verify([][]byte{signLeaf(t, caPEM, caKey, id, usages)})
			if err == nil || !strings.Contains(err.Error(), id.String()) || !strings.Contains(err.Error(), "key usage") {
				t.Fatalf("err = %v, want a key-usage rejection naming %s", err, id)
			}
		})
	}
}

func TestSignNodeRejectsEmptyHostname(t *testing.T) {
	caPEM, caKey := newCA(t)
	key := newKey(t)
	id := uuid.New()
	for _, hostname := range []string{"", ".", ".local", ".LOCAL", ".local."} {
		_, err := SignNode(caPEM, caKey, &key.PublicKey, id, hostname, epoch)
		want := `ca: certificate for node ` + id.String() + `: hostname "` + hostname + `" is empty after removing any trailing dot and ".local" suffix`
		if err == nil || err.Error() != want {
			t.Errorf("SignNode(%q) = %v, want %q", hostname, err, want)
		}
	}
	certPEM, err := SignNode(caPEM, caKey, &key.PublicKey, id, "x.local", epoch)
	if err != nil {
		t.Fatalf("SignNode(%q): %v", "x.local", err)
	}
	if got, want := parsePEM(t, certPEM).DNSNames, []string{"x", "x.local", "homestead.local"}; !slices.Equal(got, want) {
		t.Errorf("SignNode(%q) DNS names = %v, want %v", "x.local", got, want)
	}
}

func TestSignNodeStripsOneLocalSuffix(t *testing.T) {
	caPEM, caKey := newCA(t)
	key := newKey(t)
	for hostname, want := range map[string][]string{
		"kitchen":             {"kitchen", "kitchen.local", "homestead.local"},
		"kitchen.":            {"kitchen", "kitchen.local", "homestead.local"},
		"kitchen.local":       {"kitchen", "kitchen.local", "homestead.local"},
		"kitchen.local.":      {"kitchen", "kitchen.local", "homestead.local"},
		"Kitchen.LOCAL":       {"Kitchen", "Kitchen.local", "homestead.local"},
		"kitchen.local.local": {"kitchen.local", "kitchen.local.local", "homestead.local"},
	} {
		certPEM, err := SignNode(caPEM, caKey, &key.PublicKey, uuid.New(), hostname, epoch)
		if err != nil {
			t.Fatalf("SignNode(%q): %v", hostname, err)
		}
		if got := parsePEM(t, certPEM).DNSNames; !slices.Equal(got, want) {
			t.Errorf("SignNode(%q) DNS names = %v, want %v", hostname, got, want)
		}
	}
}
