// Package auth proves who calls the cluster's public API (spec §15): the
// admin, by a password set up with a one-time setup code, who logs in for a
// browser session; and scripts, by API tokens of a scope. The store holds the
// password's and the setup code's Argon2id hashes as system secrets, and the
// SHA-256 of each session ID and token, never the credential itself.
package auth

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/szatmary/homestead/internal/clock"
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
	// ErrRateLimited means a call was refused before anything was checked:
	// an attempt to log in, complete setup or change the password whose
	// address failed too recently or has another attempt in progress, or
	// that would exceed the attempts allowed in a second (Limiter); or any
	// call that hashes, IssueSetupCode among them, while another hash runs
	// (hashGate).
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
	// credential is still the one checked (whileUnchanged), and a new setup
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
