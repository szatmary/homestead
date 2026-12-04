package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"

	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// A setup code is setupCodeLength characters of setupCodeAlphabet: A to Z
// and 2 to 9, without I, O and L, which are read as 1, 0 and 1.
const (
	setupCodeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	setupCodeLength   = 8
	// unbiasedBytes is the largest multiple of the alphabet's size that is
	// at most 256: a random byte below it, modulo that size, picks each
	// character as often as every other.
	unbiasedBytes = 256 - 256%len(setupCodeAlphabet)
)

// NewSetupCode returns a new random setup code, and hash, its SHA-256
// (setupCodeHash), which the store keeps in its place. The error is always
// nil: crypto/rand.Read never returns one (a failing system random source
// crashes the program instead).
func NewSetupCode() (code string, hash []byte, err error) {
	chars := make([]byte, setupCodeLength)
	for i := range chars {
		chars[i] = setupCodeAlphabet[randomAlphabetIndex()]
	}
	code = string(chars)
	return code, setupCodeHash(code), nil
}

// randomAlphabetIndex returns a uniformly random index into
// setupCodeAlphabet. It draws random bytes until one is below unbiasedBytes.
func randomAlphabetIndex() int {
	var b [1]byte
	for {
		rand.Read(b[:])
		if int(b[0]) < unbiasedBytes {
			return int(b[0]) % len(setupCodeAlphabet)
		}
	}
}

// setupCodeHash is the SHA-256 of code, a setup code.
func setupCodeHash(code string) []byte {
	sum := sha256.Sum256([]byte(code))
	return sum[:]
}

// setupCodeKey is the store key of the setup code's secret.
var setupCodeKey = store.Key{Kind: store.KindSecret, ID: secrets.SecretSetupCode}

// SetupNeeded reports whether a setup code is outstanding, so the web page
// shows its setup form: from IssueSetupCode, which homestead init and
// homestead reset-password call, until CompleteSetup.
func (s *Service) SetupNeeded() (bool, error) {
	_, ok, err := records.Secret(s.store, secrets.SecretSetupCode)
	return ok, err
}

// IssueSetupCode makes a new setup code outstanding, in place of any that
// was, and returns it. The store keeps only its hash, as a system secret.
// The admin password, if one is set, stands until CompleteSetup replaces it.
func (s *Service) IssueSetupCode() (string, error) {
	code, hash, err := NewSetupCode()
	if err != nil {
		return "", err
	}
	if err := s.putSecret(secrets.SecretSetupCode, hash); err != nil {
		return "", err
	}
	return code, nil
}

// CompleteSetup sets password as the admin password, in place of any that
// was, if code, from a caller at addr, is the setup code outstanding, and
// then ends the code. With no code outstanding it is ErrSetupDone; while
// addr waits after a failure, or too many attempts were made, or another
// password is being checked, ErrRateLimited; with a wrong code ErrBadCode,
// which addr waits after (Limiter); and with an empty password
// ErrEmptyPassword, which leaves the code outstanding.
func (s *Service) CompleteSetup(code, password, addr string) error {
	want, ok, err := s.openSecret(secrets.SecretSetupCode)
	if err != nil {
		return err
	}
	if !ok {
		return ErrSetupDone
	}
	if !s.limiter.Allow(addr) {
		return tooManyAttempts(addr)
	}
	if subtle.ConstantTimeCompare(setupCodeHash(code), want) != 1 {
		s.limiter.Fail(addr)
		return ErrBadCode
	}
	s.limiter.Succeed(addr)
	var encoded string
	err = s.gate.run(func() error {
		var err error
		encoded, err = HashPassword(password)
		return err
	})
	if err != nil {
		return err
	}
	if err := s.putSecret(secrets.SecretAdminPassword, []byte(encoded)); err != nil {
		return err
	}
	return s.writer.Delete(setupCodeKey)
}

// ChangePassword sets newPassword as the admin password, if oldPassword is
// the admin password. With no admin password set it is ErrSetupNeeded; with
// a wrong old password ErrBadPassword; with an empty new one
// ErrEmptyPassword; and while another password is being checked,
// ErrRateLimited. The caller is the admin, by a session, so the Limiter does
// not count it.
func (s *Service) ChangePassword(oldPassword, newPassword string) error {
	stored, err := s.adminPassword()
	if err != nil {
		return err
	}
	var encoded string
	err = s.gate.run(func() error {
		match, err := VerifyPassword(stored, oldPassword)
		if err != nil {
			return err
		}
		if !match {
			return ErrBadPassword
		}
		encoded, err = HashPassword(newPassword)
		return err
	})
	if err != nil {
		return err
	}
	return s.putSecret(secrets.SecretAdminPassword, []byte(encoded))
}
