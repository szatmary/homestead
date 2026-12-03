// Package ca creates the cluster certificate authority, signs node
// certificates, and decides whether a peer's certificate is acceptable.
package ca

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

const (
	// NodeCertLifetime is how long a node certificate is valid.
	NodeCertLifetime = 30 * 24 * time.Hour

	caLifetimeYears = 10
	// backdate tolerates small clock differences between machines.
	backdate = 5 * time.Minute
)

// Create makes a self-signed cluster CA valid for ten years.
func Create(now time.Time) (certPEM []byte, key *ecdsa.PrivateKey, err error) {
	key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("ca: generate CA key: %w", err)
	}
	serial, err := newSerial()
	if err != nil {
		return nil, nil, err
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "Homestead cluster CA"},
		NotBefore:             now.Add(-backdate),
		NotAfter:              now.AddDate(caLifetimeYears, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Errorf("ca: sign CA certificate: %w", err)
	}
	return encodePEM(der), key, nil
}

// Fingerprint is the hex SHA-256 of the certificate's DER encoding; it is
// the cluster's identity.
func Fingerprint(certPEM []byte) (string, error) {
	cert, err := parseCertPEM(certPEM)
	if err != nil {
		return "", fmt.Errorf("ca: fingerprint: %w", err)
	}
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:]), nil
}

// ParseCACert parses the cluster CA certificate: input holding exactly one PEM
// certificate and nothing else but whitespace.
func ParseCACert(caCertPEM []byte) (*x509.Certificate, error) {
	cert, err := parseCertPEM(caCertPEM)
	if err != nil {
		return nil, fmt.Errorf("ca: cluster CA certificate: %w", err)
	}
	return cert, nil
}

// ClusterDNSName is the cluster's name on the local network. Every node
// certificate carries it, so a client that reaches any node by this name can
// verify that node against the cluster CA.
const ClusterDNSName = "homestead" + mdnsSuffix

// SignNode issues a server-and-client certificate for a node, with the node
// UUID as the subject common name. Its DNS names are the hostname, the
// hostname under .local, and ClusterDNSName. One trailing ".local" (in any
// case) and a trailing dot are removed from hostname first, so "kitchen.local"
// and "kitchen" give the same names. A hostname that is empty once they are
// removed is an error.
func SignNode(caCertPEM []byte, caKey *ecdsa.PrivateKey, pub *ecdsa.PublicKey,
	id uuid.UUID, hostname string, now time.Time) ([]byte, error) {
	name := bareHostname(hostname)
	if name == "" {
		return nil, fmt.Errorf("ca: certificate for node %s: hostname %q is empty after removing any trailing dot and %q suffix", id, hostname, mdnsSuffix)
	}
	caCert, err := ParseCACert(caCertPEM)
	if err != nil {
		return nil, err
	}
	serial, err := newSerial()
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: id.String()},
		NotBefore:    now.Add(-backdate),
		NotAfter:     now.Add(NodeCertLifetime),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     []string{name, name + mdnsSuffix, ClusterDNSName},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, caCert, pub, caKey)
	if err != nil {
		return nil, fmt.Errorf("ca: sign certificate for node %s: %w", id, err)
	}
	return encodePEM(der), nil
}

// mdnsSuffix is the multicast DNS domain.
const mdnsSuffix = ".local"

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
		return false, fmt.Errorf("ca: node certificate: %w", err)
	}
	renewAt := cert.NotBefore.Add(cert.NotAfter.Sub(cert.NotBefore) * 2 / 3)
	return !now.Before(renewAt), nil
}

// PeerID returns the node UUID carried in the certificate's subject.
func PeerID(cert *x509.Certificate) (uuid.UUID, error) {
	id, err := uuid.Parse(cert.Subject.CommonName)
	if err != nil {
		return uuid.Nil, fmt.Errorf("ca: certificate subject %q is not a node UUID: %w", cert.Subject.CommonName, err)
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
