package records

import (
	"fmt"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/shares"
	"github.com/szatmary/homestead/internal/store"
)

// maxShareRecordBytes is the most bytes a share record's value may hold:
// room for its longest fields and its sealed password.
const maxShareRecordBytes = 2 << 10

// Share is a live share record: its ID, and its fields.
type Share struct {
	ID string
	*pb.ShareRecord
}

// Shares returns every live share, sorted by ID (the store lists a kind in
// key order). A record that Check refuses is an error naming it.
func Shares(s *store.Store) ([]Share, error) {
	return checkedList(s, store.KindShare, CheckedShare)
}

// CheckedShare decodes r, a live share record, and returns its share if it
// passes Check: stored under a canonical UUID, with fields that follow the
// rules of shares (shares.CheckName and the others), a data key ID, and a
// sealed password of at least one byte.
func CheckedShare(r store.Record) (Share, error) {
	if err := checkEncodedSize(r, maxShareRecordBytes); err != nil {
		return Share{}, err
	}
	rec := &pb.ShareRecord{}
	if err := proto.Unmarshal(r.Value, rec); err != nil {
		return Share{}, fmt.Errorf("decode share record %q: %w", r.Key.ID, err)
	}
	if err := checkShare(r.Key.ID, rec); err != nil {
		return Share{}, fmt.Errorf("records: share record %q: %w", r.Key.ID, err)
	}
	return Share{ID: r.Key.ID, ShareRecord: rec}, nil
}

// checkShare applies Check's rules of shares to rec, stored under id.
func checkShare(id string, rec *pb.ShareRecord) error {
	parsed, err := uuid.Parse(id)
	switch {
	case err != nil:
		return fmt.Errorf("its ID is not a UUID: %w", err)
	case parsed.String() != id:
		return fmt.Errorf("its ID is not a canonical UUID, %s", parsed)
	case parsed == uuid.Nil:
		return fmt.Errorf("its ID is the nil UUID")
	}
	for _, err := range []error{
		shares.CheckName(rec.GetName()),
		shares.CheckMachine(rec.GetMachine()),
		shares.CheckShare(rec.GetShare()),
		shares.CheckUser(rec.GetUser()),
	} {
		if err != nil {
			return err
		}
	}
	if err := CheckDataKeyID(rec.GetDataKeyId()); err != nil {
		return fmt.Errorf("data_key_id: %w", err)
	}
	if len(rec.GetPassword()) <= sealOverhead {
		return fmt.Errorf("it seals no password: %d bytes is no more than sealing adds", len(rec.GetPassword()))
	}
	return nil
}

// ShareKey is the store key of the share record of id.
func ShareKey(id string) store.Key {
	return store.Key{Kind: store.KindShare, ID: id}
}

// ShareValue returns the value of the share record of s, once it passes
// Check: the error is Check's, naming the record.
func ShareValue(s Share) ([]byte, error) {
	value, err := marshalShare(s)
	if err != nil {
		return nil, err
	}
	if _, err := CheckedShare(store.Record{Key: ShareKey(s.ID), Value: value}); err != nil {
		return nil, err
	}
	return value, nil
}

// marshalShare encodes the record of s, unchecked.
func marshalShare(s Share) ([]byte, error) {
	value, err := proto.Marshal(s.ShareRecord)
	if err != nil {
		return nil, fmt.Errorf("encode share record %q: %w", s.ID, err)
	}
	return value, nil
}
