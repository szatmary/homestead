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
		protocol = "e55260b2107592fc4bd06dd30c3170610b2b5d271e360374477b45b8a6514781"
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
