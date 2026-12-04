package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/secrets"
	"github.com/szatmary/homestead/internal/store"
)

// Scope is what an API token allows (spec §15).
type Scope int

const (
	// ScopeRead allows the list, get and watch calls.
	ScopeRead Scope = iota + 1
	// ScopeWrite allows every call ScopeRead does, and every change.
	ScopeWrite
	// ScopeShell is defined and unused: it allows only calls that need it,
	// of which there are none yet.
	ScopeShell
)

// scopes is the one table of scopes: each Scope, with its name, as a token
// record holds it, and the TokenScope the public API calls it by.
var scopes = []struct {
	scope Scope
	name  string
	token pb.TokenScope
}{
	{ScopeRead, records.ScopeRead, pb.TokenScope_TOKEN_SCOPE_READ},
	{ScopeWrite, records.ScopeWrite, pb.TokenScope_TOKEN_SCOPE_WRITE},
	{ScopeShell, records.ScopeShell, pb.TokenScope_TOKEN_SCOPE_SHELL},
}

// String is s's name, as a token record holds it, or Scope(<n>) for a value
// that is no scope.
func (s Scope) String() string {
	for _, e := range scopes {
		if e.scope == s {
			return e.name
		}
	}
	return fmt.Sprintf("Scope(%d)", int(s))
}

// TokenScope is s as the public API calls it, or TOKEN_SCOPE_UNSPECIFIED for
// a value that is no scope.
func (s Scope) TokenScope() pb.TokenScope {
	for _, e := range scopes {
		if e.scope == s {
			return e.token
		}
	}
	return pb.TokenScope_TOKEN_SCOPE_UNSPECIFIED
}

// ScopeNamed returns the scope called name, as a token record holds it.
func ScopeNamed(name string) (Scope, error) {
	for _, e := range scopes {
		if e.name == name {
			return e.scope, nil
		}
	}
	return 0, fmt.Errorf("auth: %q names no scope", name)
}

// ScopeOf returns the scope that t, a TokenScope of the public API, names;
// ok is false for one that names none, as TOKEN_SCOPE_UNSPECIFIED.
func ScopeOf(t pb.TokenScope) (s Scope, ok bool) {
	for _, e := range scopes {
		if e.token == t {
			return e.scope, true
		}
	}
	return 0, false
}

// Allows reports whether a token of scope s may make a call that needs scope
// need: read allows read; write allows read and write; shell allows only
// shell.
func (s Scope) Allows(need Scope) bool {
	switch s {
	case ScopeRead:
		return need == ScopeRead
	case ScopeWrite:
		return need == ScopeRead || need == ScopeWrite
	case ScopeShell:
		return need == ScopeShell
	}
	return false
}

// authenticateToken returns the Principal of the token plain, if a live token
// record holds its SHA-256. It reads every token record: a cluster has few.
func (s *Service) authenticateToken(plain string) (Principal, error) {
	sum := opaqueSum(plain)
	var tokens []*pb.TokenRecord
	err := s.node.WithStore(func(st *store.Store, _ *secrets.Keyring) error {
		var err error
		tokens, err = records.Tokens(st)
		return err
	})
	if err != nil {
		return Principal{}, err
	}
	for _, t := range tokens {
		if subtle.ConstantTimeCompare(t.GetSha256(), sum[:]) != 1 {
			continue
		}
		scope, err := ScopeNamed(t.GetScope())
		if err != nil {
			return Principal{}, fmt.Errorf("auth: token %s: %w", t.GetId(), err)
		}
		return Principal{Scope: scope, TokenID: t.GetId()}, nil
	}
	return Principal{}, fmt.Errorf("%w: the bearer token is not a token of this cluster: it was revoked, or never was one", ErrUnauthenticated)
}

// tokenIDBytes is the number of random bytes of a token's ID: 16 hex digits,
// short enough to type when revoking it.
const tokenIDBytes = 8

// CreateToken issues an API token called name, of scope, and returns it and
// its record. The token is returned this once: the record holds only its
// SHA-256, and the record's ID, a random ID of tokenIDBytes in lowercase hex,
// is what RevokeToken takes. A name or scope that records.Check refuses is
// an error, and no token is issued.
func (s *Service) CreateToken(name string, scope Scope) (plain string, rec *pb.TokenRecord, err error) {
	plain, sum := NewOpaque()
	var id [tokenIDBytes]byte
	rand.Read(id[:]) // never fails: a failing system random source crashes the program
	rec = &pb.TokenRecord{
		Id:      hex.EncodeToString(id[:]),
		Name:    name,
		Scope:   scope.String(),
		Sha256:  sum[:],
		Created: timestamppb.New(s.clock.Now()),
	}
	value, err := proto.Marshal(rec)
	if err != nil {
		return "", nil, fmt.Errorf("auth: encode the record of token %q: %w", name, err)
	}
	if err := s.node.Write(tokenKey(rec.GetId()), value, false); err != nil {
		return "", nil, err
	}
	return plain, rec, nil
}

// RevokeToken deletes the token whose ID is id, after which it authenticates
// nothing. An ID that no live token has is ErrUnknownToken.
func (s *Service) RevokeToken(id string) error {
	k := tokenKey(id)
	ok, err := s.holds(k)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: no token has ID %q", ErrUnknownToken, id)
	}
	return s.node.Delete(k)
}

// tokenKey is the store key of the record of the token whose ID is id.
func tokenKey(id string) store.Key { return store.Key{Kind: store.KindToken, ID: id} }
