package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// The Argon2id parameters of every new password hash: 64 MiB, 2 passes and
// 2 lanes, with a 16-byte random salt and a 32-byte key. On a Pi Zero 2 W, a
// hash takes 0.8 s (task 16 addendum, section 1). A hash records its
// parameters, so changing these leaves the stored hash valid.
const (
	hashMemoryKiB = 64 << 10
	hashPasses    = 2
	hashLanes     = 2
	hashSaltBytes = 16
	hashKeyBytes  = 32
)

// The bounds of a new password (controller's ruling): at least
// minPasswordChars characters, counted as Unicode code points, and at most
// maxPasswordBytes bytes. Only a new password is held to them: Login checks
// any password against the stored hash.
const (
	minPasswordChars = 8
	maxPasswordBytes = 1024
)

// ErrPasswordLength means a new password is outside the bounds of one.
var ErrPasswordLength = fmt.Errorf("auth: a password must be at least %d characters and at most %d bytes", minPasswordChars, maxPasswordBytes)

// checkPasswordLength refuses password, a new password, unless it is within
// the bounds of one, with an error satisfying errors.Is(err,
// ErrPasswordLength) that says how it misses them.
func checkPasswordLength(password string) error {
	if n := utf8.RuneCountInString(password); n < minPasswordChars {
		return fmt.Errorf("%w; this one has %d characters", ErrPasswordLength, n)
	}
	if n := len(password); n > maxPasswordBytes {
		return fmt.Errorf("%w; this one has %d bytes", ErrPasswordLength, n)
	}
	return nil
}

// argonParams are the cost parameters of an Argon2id hash.
type argonParams struct {
	memoryKiB uint32
	passes    uint32
	lanes     uint8
}

// key derives the Argon2id key of password and salt, keyBytes long.
func (p argonParams) key(password string, salt []byte, keyBytes uint32) []byte {
	return argon2.IDKey([]byte(password), salt, p.passes, p.memoryKiB, p.lanes, keyBytes)
}

// passwordHash is an Argon2id hash of a password: the parameters it was made
// with, its salt, and the key derived.
type passwordHash struct {
	params    argonParams
	salt, key []byte
}

// hashEncoding encodes the salt and the key of an encoded hash.
var hashEncoding = base64.RawStdEncoding

// encode returns h in the standard encoding of an Argon2id hash:
// $argon2id$v=19$m=<memory in KiB>,t=<passes>,p=<lanes>$<salt>$<key>, the
// salt and key in unpadded standard base64.
func (h passwordHash) encode() string {
	return fmt.Sprintf("$argon2id$v=%d$%s$%s$%s", argon2.Version, h.params.encode(),
		hashEncoding.EncodeToString(h.salt), hashEncoding.EncodeToString(h.key))
}

// encode returns p as an encoded hash holds them: m=<memory in KiB>,
// t=<passes>,p=<lanes>.
func (p argonParams) encode() string {
	return fmt.Sprintf("m=%d,t=%d,p=%d", p.memoryKiB, p.passes, p.lanes)
}

// parsePasswordHash parses encoded, a hash in the encoding of
// passwordHash.encode. Its parameters must be in the canonical form encode
// writes, with at least one pass and one lane.
func parsePasswordHash(encoded string) (passwordHash, error) {
	fields := strings.Split(encoded, "$")
	if len(fields) != 6 || fields[0] != "" || fields[1] != "argon2id" {
		return passwordHash{}, errors.New("auth: the password hash is not an encoded Argon2id hash: $argon2id$v=...$m=...,t=...,p=...$<salt>$<key>")
	}
	if want := "v=" + strconv.Itoa(argon2.Version); fields[2] != want {
		return passwordHash{}, fmt.Errorf("auth: the password hash is of Argon2 version %q, want %q", fields[2], want)
	}
	params, err := parseArgonParams(fields[3])
	if err != nil {
		return passwordHash{}, err
	}
	salt, err := hashEncoding.DecodeString(fields[4])
	if err != nil || len(salt) == 0 {
		return passwordHash{}, fmt.Errorf("auth: the password hash's salt %q is not unpadded base64 of at least one byte", fields[4])
	}
	key, err := hashEncoding.DecodeString(fields[5])
	if err != nil || len(key) == 0 {
		return passwordHash{}, fmt.Errorf("auth: the password hash's key %q is not unpadded base64 of at least one byte", fields[5])
	}
	return passwordHash{params: params, salt: salt, key: key}, nil
}

// parseArgonParams parses field, the parameters of an encoded hash.
func parseArgonParams(field string) (argonParams, error) {
	var p argonParams
	if _, err := fmt.Sscanf(field, "m=%d,t=%d,p=%d", &p.memoryKiB, &p.passes, &p.lanes); err != nil || p.encode() != field {
		return argonParams{}, fmt.Errorf("auth: the password hash's parameters %q are not m=<memory in KiB>,t=<passes>,p=<lanes>, as whole numbers that fit", field)
	}
	if p.passes == 0 || p.lanes == 0 {
		return argonParams{}, fmt.Errorf("auth: the password hash's parameters %q have no pass or no lane", field)
	}
	return p, nil
}

// HashPassword returns an Argon2id hash of password, with a fresh random
// salt, encoded with its parameters (passwordHash.encode). Every new password
// is hashed here, so it refuses one outside the bounds (checkPasswordLength).
// It takes 64 MiB while it runs: a Service lets one hash run at a time
// (hashGate).
func HashPassword(password string) (string, error) {
	if err := checkPasswordLength(password); err != nil {
		return "", err
	}
	params := argonParams{memoryKiB: hashMemoryKiB, passes: hashPasses, lanes: hashLanes}
	salt := make([]byte, hashSaltBytes)
	rand.Read(salt) // never fails: a failing system random source crashes the program
	return passwordHash{params: params, salt: salt, key: params.key(password, salt, hashKeyBytes)}.encode(), nil
}

// VerifyPassword reports whether password is the password that encoded, a
// hash from HashPassword, hashes. It reads the parameters from encoded, so a
// hash made with other parameters still verifies. A hash that does not parse
// is an error, saying what is wrong with it. It compares in constant time.
func VerifyPassword(encoded, password string) (bool, error) {
	h, err := parsePasswordHash(encoded)
	if err != nil {
		return false, err
	}
	key := h.params.key(password, h.salt, uint32(len(h.key)))
	return subtle.ConstantTimeCompare(key, h.key) == 1, nil
}

// hashGate lets one password hash, made or verified, run at a time on a node.
// A hash takes 64 MiB, and a Pi Zero 2 W has 415 MiB (task 16 addendum,
// section 1). A hash that would start while another runs is refused at once:
// it does not queue.
type hashGate struct{ busy atomic.Bool }

// run runs hash, which makes or verifies password hashes, unless another
// hash runs: then it returns an error satisfying errors.Is(err,
// ErrRateLimited) at once, saying another login is being checked.
func (g *hashGate) run(hash func() error) error {
	if !g.busy.CompareAndSwap(false, true) {
		return fmt.Errorf("%w: another login is being checked on this node; try again in a moment", ErrRateLimited)
	}
	defer g.busy.Store(false)
	return hash()
}
