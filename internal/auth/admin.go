package auth

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net/http"
	"sync"

	"github.com/szatmary/homestead/internal/secrets"
)

// adminPassword is the admin password, as a credential: its hash is the
// system secret SecretAdminPassword.
var adminPassword = credential{
	secret:  secrets.SecretAdminPassword,
	missing: ErrSetupNeeded,
	wrong:   ErrBadPassword,
	changed: fmt.Errorf("%w: the admin password changed while this one was checked", ErrBadPassword),
}

// Login checks password, from a caller at addr, against the admin password,
// and if it matches begins a session, and returns the cookie that carries its
// ID: sent only over HTTPS, never to scripts, and never on a cross-site
// request. It fails as check does; and if the admin password changes while
// password is checked, with ErrBadPassword, and begins no session
// (whileUnchanged).
func (s *Service) Login(password, addr string) (*http.Cookie, error) {
	checked, err := s.check(adminPassword, password, addr, nil)
	if err != nil {
		return nil, err
	}
	var cookie *http.Cookie
	err = s.whileUnchanged(adminPassword, checked, func() error {
		var err error
		cookie, err = s.beginSession()
		return err
	})
	return cookie, err
}

// CheckAdminPassword checks password, from a caller at addr, against the
// admin password, as a registry client's Basic login sends it with every
// call it makes, several at once. It fails as check does: ErrBadPassword
// for a wrong one, which addr waits after, as at Login.
//
// A password that matched is remembered, as the SHA-256 of it, beside the
// hash it matched (matchedPassword): until the admin password changes, a
// call that carries it is let through with no hash, and no attempt
// counted. Each hash takes a Pi Zero 2 W most of a second, and 64 MiB, and
// the limiter lets an address make one attempt at a time: a push's calls
// would wait on each other, or be refused. The checks that do hash run one
// at a time, so the calls of a push that come at once wait for the first
// to match rather than each hashing.
func (s *Service) CheckAdminPassword(password, addr string) error {
	stored, ok, err := s.lookupSecret(adminPassword.secret)
	switch {
	case err != nil:
		return err
	case !ok:
		return adminPassword.missing
	case s.matched.is(stored, password):
		return nil
	}
	s.checkingMu.Lock()
	defer s.checkingMu.Unlock()
	if s.matched.is(stored, password) {
		return nil // a check that ran meanwhile matched it
	}
	// The hash shares the gate with the page's logins: one that runs now
	// makes this call ErrRateLimited, which the client is told, and tries
	// again.
	checked, err := s.check(adminPassword, password, addr, nil)
	if err != nil {
		return err
	}
	s.matched.set(checked, password)
	return nil
}

// matchedPassword is a password that matched the admin password's hash:
// the hash, and the password's SHA-256. A password that matched is the
// admin password while the hash is the one stored: a new password is
// stored with a hash of its own, of a fresh salt.
type matchedPassword struct {
	mu   sync.Mutex
	hash []byte
	sum  [sha256.Size]byte
}

// is reports whether password matched stored, the admin password's hash
// now, as m remembers.
func (m *matchedPassword) is(stored []byte, password string) bool {
	sum := sha256.Sum256([]byte(password))
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hash != nil && bytes.Equal(m.hash, stored) && subtle.ConstantTimeCompare(m.sum[:], sum[:]) == 1
}

// set remembers that password matched hash.
func (m *matchedPassword) set(hash []byte, password string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hash, m.sum = hash, sha256.Sum256([]byte(password))
}

// ChangePassword sets newPassword as the admin password, if oldPassword,
// from a caller at addr, is the admin password, and ends every session
// (setAdminPassword). A new password outside the bounds of one is
// ErrPasswordLength, before the old one is checked, and is not an attempt.
// Otherwise it fails as check does; and if the admin password changes while
// oldPassword is checked, with ErrBadPassword, and changes nothing
// (whileUnchanged).
func (s *Service) ChangePassword(oldPassword, newPassword, addr string) error {
	if err := checkPasswordLength(newPassword); err != nil {
		return err
	}
	var encoded string
	checked, err := s.check(adminPassword, oldPassword, addr, func() { encoded = hashPassword(newPassword) })
	if err != nil {
		return err
	}
	return s.whileUnchanged(adminPassword, checked, func() error { return s.setAdminPassword(encoded) })
}

// setAdminPassword ends every session (endSessions), then stores encoded, a
// password hash, as the admin password: a session begun with the old
// password must not outlast it. The caller holds passwordMu, so no session
// is begun between the two. The order fails closed (controller's ruling): if
// ending the sessions fails, the password is unchanged; if storing the hash
// fails, the sessions stay ended, and the admin logs in again with the old
// password. Either way the same call can be made again.
func (s *Service) setAdminPassword(encoded string) error {
	if err := s.endSessions(); err != nil {
		return err
	}
	return s.putSecret(secrets.SecretAdminPassword, []byte(encoded))
}
