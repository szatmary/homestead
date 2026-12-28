package services

import (
	"crypto/x509"
	"fmt"

	"golang.org/x/crypto/x509roots/fallback/bundle"
)

// LoadFallbackRoots makes the public CA certificates the binary carries the
// ones an HTTPS source is checked against where the system has none, as in
// the services' image, which holds the binary alone. The services' process
// calls it, once, before Run. The package fallback would do it in every
// process of the binary, and the daemons of small nodes would hold the
// certificates for nothing.
func LoadFallbackRoots() error {
	pool := x509.NewCertPool()
	for root := range bundle.Roots() {
		cert, err := x509.ParseCertificate(root.Certificate)
		if err != nil {
			return fmt.Errorf("services: a CA certificate of the binary's: %w", err)
		}
		if root.Constraint == nil {
			pool.AddCert(cert)
		} else {
			pool.AddCertWithConstraint(cert, root.Constraint)
		}
	}
	x509.SetFallbackRoots(pool)
	return nil
}
