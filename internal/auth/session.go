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

// authenticateSession returns the Principal of the session whose ID is
// plain, if it is live and has not expired.
func (s *Service) authenticateSession(plain string) (Principal, error) {
	sum := opaqueSum(plain)
	var rec *pb.SessionRecord
	var ok bool
	err := s.node.WithStore(func(st *store.Store, _ *secrets.Keyring) error {
		var err error
		rec, ok, err = records.Session(st, records.SessionID(sum[:]))
		return err
	})
	if err != nil {
		return Principal{}, err
	}
	if !ok {
		return Principal{}, fmt.Errorf("%w: the session cookie names no session: it was logged out, or never was one", ErrUnauthenticated)
	}
	if expired(rec, s.clock.Now()) {
		return Principal{}, fmt.Errorf("%w: the session expired at %s; log in again", ErrUnauthenticated, rec.GetExpires().AsTime().Format(time.RFC3339))
	}
	return Principal{Session: true}, nil
}

// beginSession writes the record of a new session, which expires
// SessionLifetime from now, and returns the cookie that carries its ID.
func (s *Service) beginSession() (*http.Cookie, error) {
	plain, sum := NewOpaque()
	expires := s.clock.Now().Add(SessionLifetime)
	value, err := proto.Marshal(&pb.SessionRecord{Sha256: sum[:], Expires: timestamppb.New(expires)})
	if err != nil {
		return nil, fmt.Errorf("auth: encode a session record: %w", err)
	}
	if err := s.node.Write(sessionKey(sum[:]), value, false); err != nil {
		return nil, err
	}
	c := sessionCookie(plain)
	c.Expires, c.MaxAge = expires, int(SessionLifetime/time.Second)
	return c, nil
}

// sessionCookie returns the cookie that carries a session ID, value, with no
// lifetime set: sent only over HTTPS, never to scripts, and never on a
// cross-site request.
func sessionCookie(value string) *http.Cookie {
	return &http.Cookie{
		Name:     SessionCookie,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
	}
}

// Logout ends the session whose ID is plain, and returns the cookie that
// clears it from the browser. A plain that names no session is
// ErrUnauthenticated.
func (s *Service) Logout(plain string) (*http.Cookie, error) {
	sum := opaqueSum(plain)
	k := sessionKey(sum[:])
	ok, err := s.holds(k)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: the session ID names no session: it was logged out, or never was one", ErrUnauthenticated)
	}
	if err := s.node.Delete(k); err != nil {
		return nil, err
	}
	cleared := sessionCookie("")
	cleared.MaxAge = -1
	return cleared, nil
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
	var sessions []*pb.SessionRecord
	err := s.node.WithStore(func(st *store.Store, _ *secrets.Keyring) error {
		var err error
		sessions, err = records.Sessions(st)
		return err
	})
	if err != nil {
		return err
	}
	for _, rec := range sessions {
		if !ends(rec) {
			continue
		}
		if err := s.node.Delete(sessionKey(rec.GetSha256())); err != nil {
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
