package auth

import (
	"fmt"
	"net/http"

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
