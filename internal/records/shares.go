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
// room for its longest fields.
const maxShareRecordBytes = 2 << 10

// Share is a live share record: its ID, the node its folder is on, and its
// fields.
type Share struct {
	ID   string
	Node uuid.UUID // node_id, parsed
	*pb.ShareRecord
}

// Shares returns every live share, sorted by ID (the store lists a kind in
// key order). A record that Check refuses is an error naming it.
func Shares(s *store.Store) ([]Share, error) {
	return checkedList(s, store.KindShare, CheckedShare)
}

// CheckedShare decodes r, a live share record, and returns its share if it
// passes Check: stored under a canonical UUID, with a name and a folder that
// follow the rules of shares (shares.CheckName, shares.CheckPath), on a node
// named by a canonical UUID.
func CheckedShare(r store.Record) (Share, error) {
	if err := checkEncodedSize(r, maxShareRecordBytes); err != nil {
		return Share{}, err
	}
	rec := &pb.ShareRecord{}
	if err := proto.Unmarshal(r.Value, rec); err != nil {
		return Share{}, fmt.Errorf("decode share record %q: %w", r.Key.ID, err)
	}
	node, err := checkShare(r.Key.ID, rec)
	if err != nil {
		return Share{}, fmt.Errorf("records: share record %q: %w", r.Key.ID, err)
	}
	return Share{ID: r.Key.ID, Node: node, ShareRecord: rec}, nil
}

// checkShare applies Check's rules of shares to rec, stored under id, and
// returns the node its folder is on.
func checkShare(id string, rec *pb.ShareRecord) (uuid.UUID, error) {
	if err := checkShareUUID("its ID", id); err != nil {
		return uuid.Nil, err
	}
	if err := checkShareUUID("node_id", rec.GetNodeId()); err != nil {
		return uuid.Nil, err
	}
	for _, err := range []error{shares.CheckName(rec.GetName()), shares.CheckPath(rec.GetPath())} {
		if err != nil {
			return uuid.Nil, err
		}
	}
	return uuid.MustParse(rec.GetNodeId()), nil
}

// checkShareUUID returns an error naming what unless s is a canonical UUID
// other than the nil UUID.
func checkShareUUID(what, s string) error {
	parsed, err := uuid.Parse(s)
	switch {
	case err != nil:
		return fmt.Errorf("%s is not a UUID: %w", what, err)
	case parsed.String() != s:
		return fmt.Errorf("%s is not a canonical UUID, %s", what, parsed)
	case parsed == uuid.Nil:
		return fmt.Errorf("%s is the nil UUID", what)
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
