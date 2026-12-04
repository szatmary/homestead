// Package auth proves who calls the cluster's public API (spec §15): the
// admin, by a password set up with a one-time setup code, who logs in for a
// browser session; and scripts, by API tokens of a scope. The store holds the
// password's hash and the setup code's hash as system secrets, and the
// SHA-256 of each session ID and token, never the credential itself.
package auth

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// The errors of the Service. Each error a Service returns for one of these
// reasons satisfies errors.Is with it, and says more.
var (
	// ErrUnauthenticated means a request carries no credential the cluster
	// accepts: no session cookie or bearer token, or one that names no live
	// session or token.
	ErrUnauthenticated = errors.New("auth: not authenticated")
	// ErrSetupNeeded means no admin password is set, so no login can
	// succeed.
	ErrSetupNeeded = errors.New("auth: no admin password is set: set one with the setup code that homestead init printed, or run homestead reset-password on a leader-eligible node for a new code")
	// ErrSetupDone means no setup code is outstanding: setup was completed
	// with the last one. homestead reset-password issues another.
	ErrSetupDone = errors.New("auth: setup is done: no setup code is outstanding; homestead reset-password issues a new one")
	// ErrBadCode means a setup code is not the one outstanding.
	ErrBadCode = errors.New("auth: wrong setup code")
	// ErrBadPassword means a password is not the admin password.
	ErrBadPassword = errors.New("auth: wrong password")
	// ErrRateLimited means an attempt to log in or complete setup was refused
	// unchecked: its address failed too recently, too many attempts were made
	// in the last second, or another password is being checked.
	ErrRateLimited = errors.New("auth: too many attempts")
	// ErrUnknownToken means no token has the ID given.
	ErrUnknownToken = errors.New("auth: no such token")
)

// RecordWriter is the write path of the node a Service runs on,
// daemon.Core's: Write stores a record, and Delete a deletion marker, only if
// the record passes records.Check and the node leads.
type RecordWriter interface {
	Write(k store.Key, value []byte, sticky bool) error
	Delete(k store.Key) error
}

// Service sets up the admin password, logs the admin in and out, issues and
// revokes API tokens, and authenticates requests. It runs on a node that
// holds the store and the cluster's data key: the leader, for every call that
// writes. It is safe for concurrent use.
type Service struct {
	store   *store.Store
	keyring *secrets.Keyring
	writer  RecordWriter
	clock   clock.Clock
	limiter *Limiter
	gate    hashGate

	// passwordMu orders the writes of the admin password, the setup code and
	// sessions against each other (controller's rulings): a write that a
	// checked password or setup code allows is made under it, only if that
	// credential is still the one checked (whileSecretIs), and a new setup
	// code is written under it too. It is never held during a hash.
	passwordMu sync.Mutex
	// credentialChecked, if set, runs when a password or a setup code has
	// matched, after the hashGate is released and before what the match
	// allows is written (afterCheck). It is a hook for tests, which change the
	// credential at that moment.
	credentialChecked func()
}

// NewService returns the Service of a node: it reads s, opens and seals the
// system secrets with keyring's data keys, writes through w, and reads the
// time from c. A node has one Service, which counts the node's attempts to
// log in and runs its password hashes one at a time.
func NewService(s *store.Store, keyring *secrets.Keyring, w RecordWriter, c clock.Clock) *Service {
	return &Service{store: s, keyring: keyring, writer: w, clock: c, limiter: NewLimiter(c)}
}

// Principal is who made a request: the admin, by a session, or the holder of
// the API token TokenID, of Scope.
type Principal struct {
	Session bool
	Scope   Scope
	TokenID string
}

// Allows reports whether p may make a call that needs scope need: a session
// allows every call, and a token what its scope allows.
func (p Principal) Allows(need Scope) bool { return p.Session || p.Scope.Allows(need) }

// Authenticate returns who made a request with headers h, by its one
// credential: the session cookie, or an "Authorization: Bearer <token>"
// header, whose scheme is case-insensitive. A request with neither, or both,
// or whose credential names no live session or token, is ErrUnauthenticated.
// It only reads the store.
func (s *Service) Authenticate(h http.Header) (Principal, error) {
	token, hasToken, err := bearerToken(h)
	if err != nil {
		return Principal{}, err
	}
	cookie, cookieErr := (&http.Request{Header: h}).Cookie(SessionCookie)
	hasCookie := cookieErr == nil // the one error is http.ErrNoCookie
	switch {
	case hasCookie && hasToken:
		return Principal{}, fmt.Errorf("%w: the request carries both a session cookie and a bearer token; send one", ErrUnauthenticated)
	case hasCookie:
		return s.authenticateSession(cookie.Value)
	case hasToken:
		return s.authenticateToken(token)
	}
	return Principal{}, fmt.Errorf("%w: the request carries no session cookie and no bearer token", ErrUnauthenticated)
}

// bearerToken returns the token of h's Authorization header; ok is false if
// h has none. A header that is not "Bearer <token>" is ErrUnauthenticated.
func bearerToken(h http.Header) (token string, ok bool, err error) {
	value := h.Get("Authorization")
	if value == "" {
		return "", false, nil
	}
	scheme, token, _ := strings.Cut(value, " ")
	if !strings.EqualFold(scheme, "Bearer") || token == "" {
		return "", false, fmt.Errorf("%w: the Authorization header is not \"Bearer <token>\"", ErrUnauthenticated)
	}
	return token, true, nil
}

// authenticateSession returns the Principal of the session whose ID is
// plain, if it is live and has not expired.
func (s *Service) authenticateSession(plain string) (Principal, error) {
	sum := opaqueSum(plain)
	rec, ok, err := records.Session(s.store, records.SessionID(sum[:]))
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

// authenticateToken returns the Principal of the token plain, if a live token
// record holds its SHA-256. It reads every token record: a cluster has few.
func (s *Service) authenticateToken(plain string) (Principal, error) {
	sum := opaqueSum(plain)
	tokens, err := records.Tokens(s.store)
	if err != nil {
		return Principal{}, err
	}
	for _, t := range tokens {
		if subtle.ConstantTimeCompare(t.GetSha256(), sum[:]) != 1 {
			continue
		}
		scope, err := scopeNamed(t.GetScope())
		if err != nil {
			return Principal{}, fmt.Errorf("auth: token %s: %w", t.GetId(), err)
		}
		return Principal{Scope: scope, TokenID: t.GetId()}, nil
	}
	return Principal{}, fmt.Errorf("%w: the bearer token is not a token of this cluster: it was revoked, or never was one", ErrUnauthenticated)
}

// opaqueBytes is the number of random bytes of a session ID or token.
const opaqueBytes = 32

// NewOpaque returns a new session ID or token: plain, 32 random bytes in
// unpadded base64url, which only its holder keeps, and sum, its SHA-256
// (opaqueSum), which the store keeps. The error is always nil:
// crypto/rand.Read never returns one (a failing system random source crashes
// the program instead).
func NewOpaque() (plain string, sum [32]byte, err error) {
	var raw [opaqueBytes]byte
	rand.Read(raw[:])
	plain = base64.RawURLEncoding.EncodeToString(raw[:])
	return plain, opaqueSum(plain), nil
}

// opaqueSum is the SHA-256 of plain, a session ID or token as its holder
// presents it.
func opaqueSum(plain string) [32]byte { return sha256.Sum256([]byte(plain)) }

// openSecret returns the value of the system secret called name; ok is false
// if there is none.
func (s *Service) openSecret(name string) ([]byte, bool, error) {
	if _, ok, err := records.Secret(s.store, name); err != nil || !ok {
		return nil, false, err
	}
	value, err := s.keyring.OpenSecret(s.store, name)
	if err != nil {
		return nil, false, err
	}
	return value, true, nil
}

// putSecret seals value as the system secret called name, with the cluster's
// current data key, and writes it.
func (s *Service) putSecret(name string, value []byte) error {
	dk, err := s.keyring.Current(s.store)
	if err != nil {
		return err
	}
	k, rec, err := secrets.SealRecord(dk, name, value)
	if err != nil {
		return err
	}
	return s.writer.Write(k, rec, false)
}

// whileSecretIs runs write, a write that a credential checked against
// checked, the value of the system secret called name, allows. It runs it
// under passwordMu, and only if the secret still holds checked: if the secret
// changed, or is gone, since the check, it returns changed and does not run
// write. So no write rests on a credential that another write replaced or
// spent while it was checked (controller's ruling).
func (s *Service) whileSecretIs(name string, checked []byte, changed error, write func() error) error {
	s.passwordMu.Lock()
	defer s.passwordMu.Unlock()
	current, ok, err := s.openSecret(name)
	if err != nil {
		return err
	}
	if !ok || !bytes.Equal(current, checked) {
		return changed
	}
	return write()
}
