package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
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
// writes, with at least one pass and one lane. A stored hash is part of a
// system secret, and its salt and key are derived from what it hashes, so
// an error names the field that is wrong and its length, never what the
// field holds (controller's ruling).
func parsePasswordHash(encoded string) (passwordHash, error) {
	fields := strings.Split(encoded, "$")
	if len(fields) != 6 || fields[0] != "" || fields[1] != "argon2id" {
		return passwordHash{}, errors.New("auth: the stored hash is not an encoded Argon2id hash: $argon2id$v=...$m=...,t=...,p=...$<salt>$<key>")
	}
	if want := "v=" + strconv.Itoa(argon2.Version); fields[2] != want {
		return passwordHash{}, fmt.Errorf("auth: the stored hash's version field, of %d bytes, is not %s", len(fields[2]), want)
	}
	params, err := parseArgonParams(fields[3])
	if err != nil {
		return passwordHash{}, err
	}
	salt, err := hashEncoding.DecodeString(fields[4])
	if err != nil || len(salt) == 0 {
		return passwordHash{}, fmt.Errorf("auth: the stored hash's salt field, of %d bytes, is not unpadded base64 of at least one byte", len(fields[4]))
	}
	key, err := hashEncoding.DecodeString(fields[5])
	if err != nil || len(key) == 0 {
		return passwordHash{}, fmt.Errorf("auth: the stored hash's key field, of %d bytes, is not unpadded base64 of at least one byte", len(fields[5]))
	}
	return passwordHash{params: params, salt: salt, key: key}, nil
}

// parseArgonParams parses field, the parameters of an encoded hash. Its
// errors do not quote field, as parsePasswordHash's do not.
func parseArgonParams(field string) (argonParams, error) {
	var p argonParams
	if _, err := fmt.Sscanf(field, "m=%d,t=%d,p=%d", &p.memoryKiB, &p.passes, &p.lanes); err != nil || p.encode() != field {
		return argonParams{}, fmt.Errorf("auth: the stored hash's parameters field, of %d bytes, is not m=<memory in KiB>,t=<passes>,p=<lanes> as whole numbers that fit", len(field))
	}
	if p.passes == 0 || p.lanes == 0 {
		return argonParams{}, errors.New("auth: the stored hash's parameters field gives no pass or no lane")
	}
	return p, nil
}

// HashPassword returns an Argon2id hash of password, with a fresh random
// salt, encoded with its parameters (passwordHash.encode). The store keeps
// the admin password and an outstanding setup code as such hashes. It applies
// no rule of length: CompleteSetup and ChangePassword apply a new password's
// (checkPasswordLength) before any hash runs. It takes 64 MiB while it runs: a
// Service lets one hash run at a time (hashGate).
func HashPassword(password string) string {
	params := argonParams{memoryKiB: hashMemoryKiB, passes: hashPasses, lanes: hashLanes}
	salt := make([]byte, hashSaltBytes)
	rand.Read(salt) // never fails: a failing system random source crashes the program
	return passwordHash{params: params, salt: salt, key: params.key(password, salt, hashKeyBytes)}.encode()
}

// VerifyPassword reports whether password, or a setup code, is what encoded,
// a hash from HashPassword, hashes. It reads the parameters from encoded, so
// a hash made with other parameters still verifies. A hash that does not
// parse is an error, saying which field is wrong. It compares in constant
// time.
func VerifyPassword(encoded, password string) (bool, error) {
	h, err := parsePasswordHash(encoded)
	if err != nil {
		return false, err
	}
	key := h.params.key(password, h.salt, uint32(len(h.key)))
	return subtle.ConstantTimeCompare(key, h.key) == 1, nil
}

// hashGate lets one hash, of a password or a setup code, made or verified,
// run at a time on a node.
// A hash takes 64 MiB, and a Pi Zero 2 W has 415 MiB (task 16 addendum,
// section 1). An attempt from the network whose hash would start while
// another runs is refused at once (run): it does not queue, so a flood of
// attempts holds no memory. Only IssueSetupCode, a local call that only root
// makes, waits its turn (wait), so that no flood of logins can keep the admin
// from a new setup code.
type hashGate struct {
	slot chan struct{} // holds a value while a hash runs
}

// newHashGate returns a hashGate that no hash holds.
func newHashGate() hashGate { return hashGate{slot: make(chan struct{}, 1)} }

// run runs hash, which makes or verifies hashes, unless another
// hash runs: then it returns an error satisfying errors.Is(err,
// ErrRateLimited) at once, saying another login is being checked.
func (g hashGate) run(hash func() error) error {
	select {
	case g.slot <- struct{}{}:
	default:
		return fmt.Errorf("%w: another login is being checked on this node; try again in a moment", ErrRateLimited)
	}
	return g.holding(hash)
}

// wait runs hash, which makes or verifies hashes, once no other hash runs,
// waiting for the one under way, if any, until ctx ends. A ctx that has ended,
// before or during the wait, is an error wrapping ctx's error, and hash does
// not run.
func (g hashGate) wait(ctx context.Context, hash func() error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("auth: wait for the password hash under way: %w", err)
	}
	select {
	case g.slot <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("auth: wait for the password hash under way: %w", ctx.Err())
	}
	return g.holding(hash)
}

// holding runs hash, which holds the gate's slot, and then frees the slot.
func (g hashGate) holding(hash func() error) error {
	defer func() { <-g.slot }()
	return hash()
}
