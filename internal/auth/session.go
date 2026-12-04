package auth

import (
	"fmt"
	"net/http"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// SessionCookie is the name of the cookie that carries a browser's session
// ID.
const SessionCookie = "homestead_session"

// SessionLifetime is how long a session lasts from the login that began it
// (spec §15).
const SessionLifetime = 30 * 24 * time.Hour

// Login checks password, from a caller at addr, against the admin password,
// and if it matches begins a session, and returns the cookie that carries its
// ID: sent only over HTTPS, never to scripts, and never on a cross-site
// request. It fails as checkAdminPassword does; and if the admin password
// changes while password is checked, with ErrBadPassword (whilePasswordIs).
func (s *Service) Login(password, addr string) (*http.Cookie, error) {
	stored, err := s.checkAdminPassword(password, addr, nil)
	if err != nil {
		return nil, err
	}
	var cookie *http.Cookie
	err = s.whilePasswordIs(stored, func() error {
		var err error
		cookie, err = s.beginSession()
		return err
	})
	return cookie, err
}

// checkAdminPassword checks password, from a caller at addr, against the
// admin password, through the Limiter and the hashGate, and if it matches
// runs then, unless then is nil, in the same hold of the gate: the hashing
// that a match leads to. It returns the hash it checked against, for
// whilePasswordIs. With no admin password set it is ErrSetupNeeded; while
// addr waits after a failure, or too many attempts were made, or another
// password is being checked, ErrRateLimited; and with a wrong password
// ErrBadPassword, which addr waits after. An error from then is returned as
// it is, after the match counts as a success for addr.
func (s *Service) checkAdminPassword(password, addr string, then func() error) (string, error) {
	stored, err := s.adminPassword()
	if err != nil {
		return "", err
	}
	if !s.limiter.Allow(addr) {
		return "", tooManyAttempts(addr)
	}
	var match bool
	err = s.gate.run(func() error {
		var err error
		if match, err = VerifyPassword(stored, password); err != nil || !match || then == nil {
			return err
		}
		return then()
	})
	if !match {
		if err != nil {
			return "", err
		}
		s.limiter.Fail(addr)
		return "", ErrBadPassword
	}
	s.limiter.Succeed(addr)
	if err != nil {
		return "", err
	}
	s.afterCheck()
	return stored, nil
}

// afterCheck runs credentialChecked, the hook of tests, if it is set.
func (s *Service) afterCheck() {
	if s.credentialChecked != nil {
		s.credentialChecked()
	}
}

// whilePasswordIs runs write, a write that a password checked against
// stored allows, if the admin password's hash is still stored
// (whileSecretIs). If the password changed after the check, it fails with
// ErrBadPassword and does not run write: a session begun, or a password set,
// with the old password must not outlast the change. The password was right
// when it was checked, so it is not a failed attempt for the Limiter.
func (s *Service) whilePasswordIs(stored string, write func() error) error {
	changed := fmt.Errorf("%w: the admin password changed while this one was checked", ErrBadPassword)
	return s.whileSecretIs(secrets.SecretAdminPassword, []byte(stored), changed, write)
}

// tooManyAttempts is the error of an attempt from addr that the Limiter
// refuses.
func tooManyAttempts(addr string) error {
	return fmt.Errorf("%w: %s failed too recently, or too many attempts were made in the last second; try again later", ErrRateLimited, addr)
}

// adminPassword returns the hash of the admin password, or ErrSetupNeeded if
// none is set.
func (s *Service) adminPassword() (string, error) {
	encoded, ok, err := s.openSecret(secrets.SecretAdminPassword)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", ErrSetupNeeded
	}
	return string(encoded), nil
}

// beginSession writes the record of a new session, which expires
// SessionLifetime from now, and returns the cookie that carries its ID.
func (s *Service) beginSession() (*http.Cookie, error) {
	plain, sum, err := NewOpaque()
	if err != nil {
		return nil, err
	}
	expires := s.clock.Now().Add(SessionLifetime)
	value, err := proto.Marshal(&pb.SessionRecord{Sha256: sum[:], Expires: timestamppb.New(expires)})
	if err != nil {
		return nil, fmt.Errorf("auth: encode a session record: %w", err)
	}
	if err := s.writer.Write(sessionKey(sum[:]), value, false); err != nil {
		return nil, err
	}
	return &http.Cookie{
		Name:     SessionCookie,
		Value:    plain,
		Path:     "/",
		Expires:  expires,
		MaxAge:   int(SessionLifetime / time.Second),
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
	}, nil
}

// Logout ends the session whose ID is plain. A plain that names no session
// is ErrUnauthenticated.
func (s *Service) Logout(plain string) error {
	sum := opaqueSum(plain)
	k := sessionKey(sum[:])
	_, ok, err := s.store.Get(k)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: the session ID names no session: it was logged out, or never was one", ErrUnauthenticated)
	}
	return s.writer.Delete(k)
}

// SweepSessions deletes the record of every session that has expired. The
// first error ends the sweep.
func (s *Service) SweepSessions() error {
	now := s.clock.Now()
	return s.deleteSessions(func(rec *pb.SessionRecord) bool { return expired(rec, now) })
}

// endSessions deletes the record of every session, as a change of the admin
// password does: the old password may be known to someone else. API tokens
// are separate credentials, revoked one at a time, and stay valid. The first
// error ends it.
func (s *Service) endSessions() error {
	return s.deleteSessions(func(*pb.SessionRecord) bool { return true })
}

// deleteSessions deletes the record of every session for which ends is true.
// The first error ends it.
func (s *Service) deleteSessions(ends func(*pb.SessionRecord) bool) error {
	sessions, err := records.Sessions(s.store)
	if err != nil {
		return err
	}
	for _, rec := range sessions {
		if !ends(rec) {
			continue
		}
		if err := s.writer.Delete(sessionKey(rec.GetSha256())); err != nil {
			return err
		}
	}
	return nil
}

// sessionKey is the store key of the record of the session whose ID's
// SHA-256 is sum.
func sessionKey(sum []byte) store.Key {
	return store.Key{Kind: store.KindSession, ID: records.SessionID(sum)}
}

// expired reports whether the session rec has expired at now.
func expired(rec *pb.SessionRecord, now time.Time) bool {
	return !now.Before(rec.GetExpires().AsTime())
}
