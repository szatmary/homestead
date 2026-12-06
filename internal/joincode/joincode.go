// Package joincode is the cryptographic core of the short-code exchange a new
// machine and the cluster run when it joins. Each side shows the user a
// six-digit code; the codes match only if neither side's keys were substituted.
//
// The exchange is commit-then-reveal: the new node commits to a random nonce,
// the leader answers with its own nonce, then the new node reveals. Neither
// side can pick its input after seeing the other's.
package joincode

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"fmt"
)

const (
	commitLabel = "homestead-join-commit"
	codeLabel   = "homestead-join-code"
	codeModulus = 1_000_000
)

// Nonce is a random value one side contributes to the exchange.
type Nonce [32]byte

// NewNonce returns a fresh random nonce. The error is always nil:
// crypto/rand.Read never returns one (a failing system random source crashes
// the program instead).
func NewNonce() (Nonce, error) {
	var n Nonce
	rand.Read(n[:])
	return n, nil
}

// Commit returns the commitment to n: SHA-256 of the commit label then n.
func Commit(n Nonce) [32]byte {
	h := sha256.New()
	h.Write([]byte(commitLabel))
	h.Write(n[:])
	return [32]byte(h.Sum(nil))
}

// VerifyReveal reports whether n is the nonce commit was made from. It runs in
// constant time.
func VerifyReveal(commit [32]byte, n Nonce) bool {
	expected := Commit(n)
	return subtle.ConstantTimeCompare(commit[:], expected[:]) == 1
}

// Code returns the six-digit comparison code. It covers all three of the new
// node's public keys and both CA fingerprints (spec §11, step 4), each as
// both sides hold it:
//   - nodeCertPub, nodeWrapPub and nodeWebPub are the new node's certificate,
//     wrapping and web public keys, encoded as its node record holds them:
//     the PKIX DER of its ML-DSA-65 key, its MLKEM768-X25519 key's Bytes(),
//     and the PKIX DER of its ECDSA P-256 key;
//   - caFingerprint and webCAFingerprint are ca.Fingerprint of the cluster CA
//     and web CA certificates.
//
// It hashes the label, then each input with a 4-byte big-endian length
// prefix, in the order of the parameters.
func Code(nodeCertPub, nodeWrapPub, nodeWebPub []byte, caFingerprint, webCAFingerprint string, nodeNonce, leaderNonce Nonce) string {
	h := sha256.New()
	h.Write([]byte(codeLabel))
	for _, input := range [][]byte{nodeCertPub, nodeWrapPub, nodeWebPub, []byte(caFingerprint), []byte(webCAFingerprint), nodeNonce[:], leaderNonce[:]} {
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(input)))
		h.Write(length[:])
		h.Write(input)
	}
	sum := h.Sum(nil)
	return fmt.Sprintf("%06d", binary.BigEndian.Uint64(sum[:8])%codeModulus)
}
