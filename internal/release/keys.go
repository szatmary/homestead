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
var publicKeys = []string{}

// BuiltIn returns the keys built into this program, or ErrNoKey.
func BuiltIn() (Keys, error) {
	if len(publicKeys) == 0 {
		return nil, ErrNoKey
	}
	var keys Keys
	for i, text := range publicKeys {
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
