// Package auth proves who calls the cluster's public API (spec §15): the
// admin, by a password, who logs in for a browser session; and scripts, by
// API tokens of a scope. The first password is set with no code, while the
// cluster is open; a new one, with the one-time setup code that homestead
// reset-password prints. The store holds the password's and the setup code's
// Argon2id hashes as system secrets, and the SHA-256 of each session ID and
// token, never the credential itself.
//
// A node has one Service for its whole run. The Service holds no store: it
// reads the one its node holds at each call (Node.WithStore), so it follows
// the node's role changes, and on a node that holds no store, a worker, each
// call fails with the node's error.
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
	ErrSetupNeeded = errors.New("auth: no admin password is set: set one at the web page, from its Set password banner")
	// ErrPasswordSet means the first admin password, which needs no setup
	// code, was to be set, but one is set already.
	ErrPasswordSet = errors.New("auth: an admin password is set already: change it after logging in, or set a new one with the setup code that homestead reset-password prints")
	// ErrSetupDone means no setup code is outstanding: setup was completed
	// with the last one. homestead reset-password issues another.
	ErrSetupDone = errors.New("auth: setup is done: no setup code is outstanding; homestead reset-password issues a new one")
	// ErrBadCode means a setup code is not the one outstanding.
	ErrBadCode = errors.New("auth: wrong setup code")
	// ErrBadPassword means a password is not the admin password.
	ErrBadPassword = errors.New("auth: wrong password")
	// ErrRateLimited means an attempt to log in, complete setup or change the
	// password was refused before anything was checked: its address failed
	// too recently or has another attempt in progress, or it would exceed the
	// attempts allowed in a second (limiter), or another hash runs
	// (hashGate).
	ErrRateLimited = errors.New("auth: too many attempts")
	// ErrUnknownToken means no token has the ID given.
	ErrUnknownToken = errors.New("auth: no such token")
)

// Node is the node a Service runs on, as daemon.Core is: the store it holds,
// with the keyring of the data keys it unwraps from that store, and its write
// path.
type Node interface {
	// WithStore runs use with the node's store and keyring, which stay the
	// node's until use returns: no change of the node's role releases them
	// meanwhile. On a node that holds no store it is an error, and use does
	// not run. use must not call WithStore.
	WithStore(use func(*store.Store, *secrets.Keyring) error) error
	// Write stores a record, and Delete a deletion marker, only if the record
	// passes records.Check and the node leads.
	Write(k store.Key, value []byte) error
	Delete(k store.Key) error
}

// Service sets up the admin password, logs the admin in and out, issues and
// revokes API tokens, and authenticates requests. It runs on a node that
// holds the store and the cluster's data key: the leader, for every call that
// writes. It is safe for concurrent use.
type Service struct {
	node    Node
	clock   clock.Clock
	limiter *limiter
	gate    hashGate

	// passwordMu orders the writes of the admin password, the setup code and
	// sessions against each other (controller's rulings): a write that a
	// checked password or setup code allows is made under it, only if that
	// credential is still the one checked (whileUnchanged), and a new setup
	// code is written under it too. It is never held during a hash.
	passwordMu sync.Mutex
	// matched is the admin password the last check of a registry client's
	// login found right (CheckAdminPassword), which checkingMu orders.
	matched    matchedPassword
	checkingMu sync.Mutex
	// credentialChecked, if set, runs when a password or a setup code has
	// matched, after the hashGate is released and before what the match
	// allows is written (afterCheck). It is a hook for tests, which change the
	// credential at that moment.
	credentialChecked func()
}

// NewService returns the Service of node n: it reads n's store, and opens and
// seals the system secrets with n's keyring, through n.WithStore, at each
// call; it writes through n; and it reads the time from c. A node has one
// Service for its whole run, through every change of its role: it counts the
// node's attempts to log in, and runs its password hashes one at a time.
func NewService(n Node, c clock.Clock) *Service {
	return &Service{node: n, clock: c, limiter: newLimiter(c), gate: newHashGate()}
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

// holds reports whether the node's store holds a live record at k.
func (s *Service) holds(k store.Key) (ok bool, err error) {
	err = s.node.WithStore(func(st *store.Store, _ *secrets.Keyring) error {
		var err error
		_, ok, err = st.Get(k)
		return err
	})
	return ok, err
}
