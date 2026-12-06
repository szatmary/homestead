package auth

import (
	"bytes"
	"fmt"

	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// A credential is something a caller proves it knows, whose Argon2id hash a
// system secret holds: the admin password (adminPassword) or the setup code
// (setupCode). Both are checked the same way (check), and a write that a
// match allows is made only while the hash is the one matched
// (whileUnchanged).
type credential struct {
	secret  string // the name of the system secret that holds the hash
	missing error  // the error when no hash is stored
	wrong   error  // the error when what a caller gives does not match
	changed error  // the error when the hash changed while it was checked
}

// check checks given, from a caller at addr, against c's hash, through the
// Limiter and the hashGate, and if it matches runs then, unless then is nil,
// in the same hold of the gate: the hashing that a match leads to. It returns
// the hash it checked against, for whileUnchanged. The hash is read once, so
// one deleted concurrently is either checked or missing. With no hash stored
// it is c.missing. While addr waits after a failure or has another attempt
// in flight, or too many attempts were made in the last second, or another
// hash runs, it is ErrRateLimited. If given does not match it is c.wrong,
// which addr waits after.
func (s *Service) check(c credential, given, addr string, then func()) ([]byte, error) {
	stored, ok, err := s.lookupSecret(c.secret)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, c.missing
	}
	if !s.limiter.Allow(addr) {
		return nil, tooManyAttempts(addr)
	}
	var match bool
	err = s.gate.run(func() error {
		var err error
		if match, err = VerifyPassword(string(stored), given); match && then != nil {
			then()
		}
		return err
	})
	switch {
	case err != nil: // another hash ran, or the stored hash does not parse: nothing was checked
		s.limiter.Release(addr)
		return nil, err
	case !match:
		s.limiter.Fail(addr)
		return nil, c.wrong
	}
	s.limiter.Succeed(addr)
	s.afterCheck()
	return stored, nil
}

// tooManyAttempts is the error of an attempt from addr that the Limiter
// refuses.
func tooManyAttempts(addr string) error {
	return fmt.Errorf("%w: %s failed too recently or has another attempt in progress, or too many attempts were made in the last second; try again later", ErrRateLimited, addr)
}

// afterCheck runs credentialChecked, the hook of tests, if it is set.
func (s *Service) afterCheck() {
	if s.credentialChecked != nil {
		s.credentialChecked()
	}
}

// whileUnchanged runs write, a write that a match against checked, c's hash,
// allows. It runs it under passwordMu, and only if c's secret still holds
// checked: if the hash changed, or is gone, since the check, it returns
// c.changed and does not run write (controller's rulings). So no write rests
// on a credential that another write replaced or spent while it was checked.
// Every hash has a fresh salt, so a hash replaced by one of the same password
// or code still differs. A refusal here is not a failed attempt for the
// Limiter: what the caller gave matched when it was checked.
func (s *Service) whileUnchanged(c credential, checked []byte, write func() error) error {
	s.passwordMu.Lock()
	defer s.passwordMu.Unlock()
	current, ok, err := s.lookupSecret(c.secret)
	if err != nil {
		return err
	}
	if !ok || !bytes.Equal(current, checked) {
		return c.changed
	}
	return write()
}

// lookupSecret opens the system secret called name from one read of the
// node's store (secrets.Keyring.LookupSecret); ok is false if it is missing.
func (s *Service) lookupSecret(name string) (value []byte, ok bool, err error) {
	err = s.node.WithStore(func(st *store.Store, kr *secrets.Keyring) error {
		var err error
		value, ok, err = kr.LookupSecret(st, name)
		return err
	})
	return value, ok, err
}

// putSecret seals value as the system secret called name, with the cluster's
// current data key, and writes it.
func (s *Service) putSecret(name string, value []byte) error {
	var k store.Key
	var rec []byte
	err := s.node.WithStore(func(st *store.Store, kr *secrets.Keyring) error {
		dk, err := kr.Current(st)
		if err != nil {
			return err
		}
		k, rec, err = secrets.SealRecord(dk, name, value)
		return err
	})
	if err != nil {
		return err
	}
	return s.node.Write(k, rec, false)
}
