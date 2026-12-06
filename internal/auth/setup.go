package auth

import (
	"context"
	"crypto/rand"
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

// NewSetupCode returns a new random setup code. IssueSetupCode stores its
// hash.
func NewSetupCode() string {
	chars := make([]byte, setupCodeLength)
	for i := range chars {
		chars[i] = setupCodeAlphabet[randomAlphabetIndex()]
	}
	return string(chars)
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

// setupCode is the setup code, as a credential: its hash is the system
// secret SecretSetupCode, while a code is outstanding.
var setupCode = credential{
	secret:  secrets.SecretSetupCode,
	missing: ErrSetupDone,
	wrong:   ErrBadCode,
	changed: fmt.Errorf("%w: the setup code was used, or replaced by a newer one, while this one was checked", ErrSetupDone),
}

// setupCodeKey is the store key of the setup code's secret.
var setupCodeKey = store.Key{Kind: store.KindSecret, ID: secrets.SecretSetupCode}

// SetupNeeded reports whether a setup code is outstanding, so the web page
// shows its setup form: from IssueSetupCode, which homestead reset-password
// calls, until CompleteSetup.
func (s *Service) SetupNeeded() (needed bool, err error) {
	err = s.node.WithStore(func(st *store.Store, _ *secrets.Keyring) error {
		var err error
		_, needed, err = records.Secret(st, secrets.SecretSetupCode)
		return err
	})
	return needed, err
}

// IssueSetupCode makes a new setup code outstanding, in place of any that
// was, and returns it. The store keeps only its Argon2id hash, as a system
// secret, with the parameters of a password's (controller's ruling): a
// machine removed from the cluster keeps its copy of the store and the data
// key (spec §8), and must not recover an outstanding code from it quickly.
// The hash runs through the hashGate. homestead init and homestead
// reset-password call IssueSetupCode, locally and only as root, so it is never
// refused for another hash under way, as an attempt from the network is: it
// waits for that hash to finish, until ctx ends, and then returns an error
// wrapping ctx's. The admin password, if one is set, stands until
// CompleteSetup replaces it. It writes the code under passwordMu, so the code
// cannot change between a CompleteSetup's last look at it and its deletion
// of it.
func (s *Service) IssueSetupCode(ctx context.Context) (string, error) {
	code := NewSetupCode()
	var encoded string
	if err := s.gate.wait(ctx, func() error { encoded = HashPassword(code); return nil }); err != nil {
		return "", err
	}
	s.passwordMu.Lock()
	defer s.passwordMu.Unlock()
	if err := s.putSecret(secrets.SecretSetupCode, []byte(encoded)); err != nil {
		return "", err
	}
	return code, nil
}

// PasswordSet reports whether an admin password is set. Until one is, the
// cluster is open: every call is allowed with no credential.
func (s *Service) PasswordSet() (set bool, err error) {
	err = s.node.WithStore(func(st *store.Store, _ *secrets.Keyring) error {
		var err error
		_, set, err = records.Secret(st, secrets.SecretAdminPassword)
		return err
	})
	return set, err
}

// SetFirstPassword sets password as the admin password of a cluster that has
// none, with no setup code: until one is set, anyone who can reach the page
// can do anything, so a code would guard nothing. A password outside the
// bounds of one is ErrPasswordLength. A cluster that has one already is
// ErrPasswordSet, before any hash runs: anyone may make this call, and no
// Limiter guards it, so it must not take the hashGate's slot from the
// admin's logins once it can set nothing (controller's ruling). That is
// checked again under passwordMu, after the hash, so two callers cannot
// both set the first one. The hash runs through the hashGate.
func (s *Service) SetFirstPassword(password string) error {
	if err := checkPasswordLength(password); err != nil {
		return err
	}
	if err := s.wantNoPassword(); err != nil {
		return err
	}
	var encoded string
	if err := s.gate.run(func() error { encoded = HashPassword(password); return nil }); err != nil {
		return err
	}
	s.passwordMu.Lock()
	defer s.passwordMu.Unlock()
	if err := s.wantNoPassword(); err != nil {
		return err
	}
	return s.putSecret(secrets.SecretAdminPassword, []byte(encoded))
}

// wantNoPassword is ErrPasswordSet if an admin password is set.
func (s *Service) wantNoPassword() error {
	set, err := s.PasswordSet()
	if err != nil {
		return err
	}
	if set {
		return ErrPasswordSet
	}
	return nil
}

// CompleteSetup sets password as the admin password, in place of any that
// was, if code, from a caller at addr, is the setup code outstanding, in
// either case; ends every session (setAdminPassword); and then ends the
// code. A password outside the bounds of one is ErrPasswordLength, before
// anything else is checked: it leaves the code outstanding, and is not an
// attempt. Otherwise it fails as check does: with no code outstanding,
// ErrSetupDone; and with a wrong code, ErrBadCode. A setup code is
// single-use (controller's ruling): if the code was used, or replaced by a
// newer one, while it was checked, it is ErrSetupDone, and nothing is
// written (whileUnchanged). A write that fails leaves the code outstanding,
// so the same call can be made again.
func (s *Service) CompleteSetup(code, password, addr string) error {
	if err := checkPasswordLength(password); err != nil {
		return err
	}
	// The alphabet is upper case, and has no letters that case could
	// confuse, so a code typed in lower case is the same code.
	var encoded string
	checked, err := s.check(setupCode, strings.ToUpper(code), addr, func() { encoded = HashPassword(password) })
	if err != nil {
		return err
	}
	return s.whileUnchanged(setupCode, checked, func() error {
		if err := s.setAdminPassword(encoded); err != nil {
			return err
		}
		return s.node.Delete(setupCodeKey)
	})
}
