package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
)

// opaqueBytes is the number of random bytes of a session ID or token.
const opaqueBytes = 32

// NewOpaque returns a new session ID or token: plain, 32 random bytes in
// unpadded base64url, which only its holder keeps, and sum, its SHA-256
// (opaqueSum), which the store keeps.
func NewOpaque() (plain string, sum [32]byte) {
	var raw [opaqueBytes]byte
	rand.Read(raw[:]) // never fails: a failing system random source crashes the program
	plain = base64.RawURLEncoding.EncodeToString(raw[:])
	return plain, opaqueSum(plain)
}

// opaqueSum is the SHA-256 of plain, a session ID or token as its holder
// presents it.
func opaqueSum(plain string) [32]byte { return sha256.Sum256([]byte(plain)) }
