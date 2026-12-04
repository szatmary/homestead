package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"strings"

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
// It writes the code under passwordMu, so the code cannot change between a
// CompleteSetup's last look at it and its deletion of it.
func (s *Service) IssueSetupCode() (string, error) {
	code, hash, err := NewSetupCode()
	if err != nil {
		return "", err
	}
	s.passwordMu.Lock()
	defer s.passwordMu.Unlock()
	if err := s.putSecret(secrets.SecretSetupCode, hash); err != nil {
		return "", err
	}
	return code, nil
}

// CompleteSetup sets password as the admin password, in place of any that
// was, if code, from a caller at addr, is the setup code outstanding, in
// either case; ends every session (setAdminPassword); and then ends the
// code. A password outside the bounds of one is ErrPasswordLength, before
// anything else is checked: it leaves the code outstanding, and is not an
// attempt. With no code outstanding it is ErrSetupDone; while addr waits
// after a failure, or too many attempts were made, or another password is
// being checked, ErrRateLimited; and with a wrong code ErrBadCode, which
// addr waits after (Limiter). A setup code is single-use (controller's
// ruling): if the code was used, or replaced by a newer one, while it was
// checked, it is ErrSetupDone, and nothing is written (whileSecretIs).
func (s *Service) CompleteSetup(code, password, addr string) error {
	if err := checkPasswordLength(password); err != nil {
		return err
	}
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
	// The alphabet is upper case, and has no letters that case could
	// confuse, so a code typed in lower case is the same code.
	if subtle.ConstantTimeCompare(setupCodeHash(strings.ToUpper(code)), want) != 1 {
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
	s.afterCheck()
	spent := fmt.Errorf("%w: the setup code was used, or replaced by a newer one, while this one was checked", ErrSetupDone)
	return s.whileSecretIs(secrets.SecretSetupCode, want, spent, func() error {
		if err := s.setAdminPassword(encoded); err != nil {
			return err
		}
		return s.writer.Delete(setupCodeKey)
	})
}

// ChangePassword sets newPassword as the admin password, if oldPassword,
// from a caller at addr, is the admin password, and ends every session
// (setAdminPassword). A new password outside the bounds of one is
// ErrPasswordLength, before the old one is checked, and is not an attempt.
// Otherwise it fails as checkAdminPassword does; and if the admin password
// changes while oldPassword is checked, with ErrBadPassword
// (whilePasswordIs).
func (s *Service) ChangePassword(oldPassword, newPassword, addr string) error {
	if err := checkPasswordLength(newPassword); err != nil {
		return err
	}
	var encoded string
	stored, err := s.checkAdminPassword(oldPassword, addr, func() error {
		var err error
		encoded, err = HashPassword(newPassword)
		return err
	})
	if err != nil {
		return err
	}
	return s.whilePasswordIs(stored, func() error { return s.setAdminPassword(encoded) })
}

// setAdminPassword stores encoded, a password hash, as the admin password,
// and ends every session (endSessions): one begun with the old password must
// not outlast it. The caller holds passwordMu, so no session is begun
// between the two.
func (s *Service) setAdminPassword(encoded string) error {
	if err := s.putSecret(secrets.SecretAdminPassword, []byte(encoded)); err != nil {
		return err
	}
	return s.endSessions()
}
