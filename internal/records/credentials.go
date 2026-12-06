package records

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/store"
)

// The records of the credentials that callers of the public API present
// (spec §15): an API token's record, and a browser session's. Each holds
// only the SHA-256 of its credential, never the credential itself.

// The names of the scopes a token record holds (spec §15): read allows the
// list, get and watch calls; write adds every change; shell is defined and
// unused.
const (
	ScopeRead  = "read"
	ScopeWrite = "write"
	ScopeShell = "shell"
)

// The limits on the encoded size of a token record and of a session record.
// Each holds a few short fields, under 200 bytes encoded; the limits leave
// room for fields to come.
const (
	maxTokenRecordBytes   = 1 << 10
	maxSessionRecordBytes = 1 << 10
)

// SessionID is the store ID of the session record of the session ID whose
// SHA-256 is sum: sum in lowercase hex. It is the one place that builds the
// ID.
func SessionID(sum []byte) string { return hex.EncodeToString(sum) }

// Tokens returns every live token record. A record that Check refuses is an
// error naming it.
func Tokens(s *store.Store) ([]*pb.TokenRecord, error) {
	return checkedList(s, store.KindToken, checkedToken)
}

// Sessions returns every live session record. A record that Check refuses is
// an error naming it.
func Sessions(s *store.Store) ([]*pb.SessionRecord, error) {
	return checkedList(s, store.KindSession, checkedSession)
}

// Session returns the live session record stored under id; ok is false if
// there is none. A record that Check refuses is an error naming it.
func Session(s *store.Store, id string) (*pb.SessionRecord, bool, error) {
	return checkedGet(s, store.Key{Kind: store.KindSession, ID: id}, checkedSession)
}

// checkedToken decodes r, a live token record, and returns it if it passes
// Check.
func checkedToken(r store.Record) (*pb.TokenRecord, error) {
	if err := checkEncodedSize(r, maxTokenRecordBytes); err != nil {
		return nil, err
	}
	t := &pb.TokenRecord{}
	if err := proto.Unmarshal(r.Value, t); err != nil {
		return nil, fmt.Errorf("decode token record %q: %w", r.Key.ID, err)
	}
	if err := checkToken(r.Key.ID, t); err != nil {
		return nil, fmt.Errorf("records: token record %q: %w", r.Key.ID, err)
	}
	return t, nil
}

// checkToken applies Check's rules of token records to t, stored under id.
func checkToken(id string, t *pb.TokenRecord) error {
	if t.GetId() != id {
		return fmt.Errorf("its id field %q is not the ID of its key", t.GetId())
	}
	if err := CheckName(t.GetName()); err != nil {
		return err
	}
	switch t.GetScope() {
	case ScopeRead, ScopeWrite, ScopeShell:
	default:
		return fmt.Errorf("its scope %q is not %s, %s or %s", t.GetScope(), ScopeRead, ScopeWrite, ScopeShell)
	}
	if err := checkCredentialSum(t.GetSha256()); err != nil {
		return err
	}
	return checkTime("created", t.GetCreated())
}

// checkedSession decodes r, a live session record, and returns it if it
// passes Check.
func checkedSession(r store.Record) (*pb.SessionRecord, error) {
	if err := checkEncodedSize(r, maxSessionRecordBytes); err != nil {
		return nil, err
	}
	s := &pb.SessionRecord{}
	if err := proto.Unmarshal(r.Value, s); err != nil {
		return nil, fmt.Errorf("decode session record %q: %w", r.Key.ID, err)
	}
	if err := checkSession(r.Key.ID, s); err != nil {
		return nil, fmt.Errorf("records: session record %q: %w", r.Key.ID, err)
	}
	return s, nil
}

// checkSession applies Check's rules of session records to s, stored under
// id.
func checkSession(id string, s *pb.SessionRecord) error {
	if err := checkCredentialSum(s.GetSha256()); err != nil {
		return err
	}
	if want := SessionID(s.GetSha256()); id != want {
		return fmt.Errorf("it is not stored under %q, the lowercase hex of its sha256", want)
	}
	return checkTime("expires", s.GetExpires())
}

// checkCredentialSum returns an error unless sum, the sha256 field of a token
// or session record, is a SHA-256.
func checkCredentialSum(sum []byte) error {
	if len(sum) != sha256.Size {
		return fmt.Errorf("its sha256 is %d bytes, not %d", len(sum), sha256.Size)
	}
	return nil
}
