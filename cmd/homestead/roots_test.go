package main

import (
	"crypto/x509"
	"testing"

	"github.com/szatmary/homestead/internal/services"
)

// Only the services' process loads the CA certificates the binary carries:
// no package sets them as the binary starts, in the daemon of every node.
func TestStartingLoadsNoFallbackRoots(t *testing.T) {
	// The roots can be set once a process: a second time panics.
	if err := services.LoadFallbackRoots(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if recover() == nil {
			t.Error("LoadFallbackRoots set no fallback roots")
		}
	}()
	x509.SetFallbackRoots(x509.NewCertPool())
}
