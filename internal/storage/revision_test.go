package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"testing"
)

// The storage revision is decided again with each change of the protocol.
func TestRevisionPinned(t *testing.T) {
	const (
		revision = 1
		protocol = "9516a7e397a3963fbe6581a751b58d7053750695e65afc88763e19810cd62f4d"
	)
	text, err := os.ReadFile("../../proto/homestead/v1/storage.proto")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(text)
	if got := hex.EncodeToString(sum[:]); Revision != revision || got != protocol {
		t.Errorf("Revision is %d and storage.proto's sha256 %s, pinned as %d and %s: raise Revision if a storage-client that runs on from the last build would misbehave beside this one, then update the test", Revision, got, revision, protocol)
	}
}
