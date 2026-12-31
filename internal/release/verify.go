package release

import (
	"crypto/mldsa"
	"errors"
)

// signing is how a manifest is signed and its signature checked: the context
// keeps a signature that the key made for anything else from passing for a
// release's.
var signing = &mldsa.Options{Context: "homestead release"}

// The refusals of Keys.Verify.
var (
	ErrNoKey     = errors.New("no release key is built in")
	ErrSignature = errors.New("not signed by Homestead's release key")
)

// Keys are the public keys whose signature makes a release one to install.
type Keys []*mldsa.PublicKey

// Verify returns the manifest that the file manifest holds, once one of the
// keys has signed the file's bytes with sig, the signature's file. It reads
// nothing of the manifest before. With no key it refuses every release.
func (k Keys) Verify(manifest, sig []byte) (Manifest, error) {
	if len(k) == 0 {
		return Manifest{}, ErrNoKey
	}
	for _, key := range k {
		if mldsa.Verify(key, manifest, sig, signing) == nil {
			return decode(manifest)
		}
	}
	return Manifest{}, ErrSignature
}

// Verify is Keys.Verify with the keys built into this program.
func Verify(manifest, sig []byte) (Manifest, error) {
	keys, err := BuiltIn()
	if err != nil {
		return Manifest{}, err
	}
	return keys.Verify(manifest, sig)
}

// Sign returns the signature's file for the manifest's file manifest, made
// with key.
func Sign(key *mldsa.PrivateKey, manifest []byte) ([]byte, error) {
	return key.Sign(nil, manifest, signing)
}
