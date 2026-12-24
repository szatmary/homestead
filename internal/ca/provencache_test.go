package ca

import (
	"testing"
	"time"
)

// Every node call checks the peer's certificate, so a certificate already
// proven must not have its signatures verified again, while each check still
// judges it at its own time.
func TestVerifyChainProvesACertificateOnce(t *testing.T) {
	caPEM, caKey := newCA(t)
	m := newMember(t, caPEM, caKey, epoch)
	clock := epoch
	chain, err := VerifyChain(caPEM, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	raw := [][]byte{m.rawCert}
	check := func() error {
		id, leaf, err := chain(raw)
		if err == nil && (id != m.id || leaf == nil) {
			t.Fatalf("id = %v, leaf = %v, want node %v and its certificate", id, leaf, m.id)
		}
		return err
	}
	if err := check(); err != nil {
		t.Fatal(err)
	}
	if n := testing.AllocsPerRun(10, func() { _ = check() }); n > 0 {
		t.Errorf("checking a certificate again allocates %v times, want 0", n)
	}
	clock = epoch.Add(-time.Hour) // before the certificate's NotBefore
	if check() == nil {
		t.Error("a certificate proven once was accepted before its NotBefore")
	}
	clock = epoch.AddDate(11, 0, 0) // after the CA's NotAfter
	if check() == nil {
		t.Error("a certificate proven once was accepted after the CA expired")
	}
	clock = epoch
	other, otherKey := newCA(t)
	forged := newMember(t, other, otherKey, epoch)
	if _, _, err := chain([][]byte{forged.rawCert}); err == nil {
		t.Error("another CA's certificate was accepted")
	}
}
