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
		protocol = "0fdb71c1c07cec5427e062d887a7994e21cd7072feaa2790ab982ce27fd61e2c"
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
