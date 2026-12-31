package release

import (
	"crypto/mldsa"
	"encoding/base64"
	"fmt"
)

// publicKeys are the public halves of the keys that sign Homestead's
// releases, each an ML-DSA-65 key as scripts/sign-release prints it. A release
// needs the signature of one. It is a list so that a key can be replaced: a
// release signed with the old key brings the new one, and a later release
// drops the old. With none, no release can be installed by homestead-fix, nor
// made.
var publicKeys = []string{
	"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",
}

// BuiltIn returns the keys built into this program.
func BuiltIn() (Keys, error) { return decodeKeys(publicKeys) }

// decodeKeys returns the keys that texts, as publicKeys, hold, or ErrNoKey if
// there are none.
func decodeKeys(texts []string) (Keys, error) {
	if len(texts) == 0 {
		return nil, ErrNoKey
	}
	var keys Keys
	for i, text := range texts {
		key, err := decodeKey(text)
		if err != nil {
			return nil, fmt.Errorf("release key %d: %w", i+1, err)
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// EncodeKey returns key as publicKeys holds it.
func EncodeKey(key *mldsa.PublicKey) string { return base64.StdEncoding.EncodeToString(key.Bytes()) }

func decodeKey(text string) (*mldsa.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return nil, err
	}
	return mldsa.NewPublicKey(mldsa.MLDSA65(), raw)
}
