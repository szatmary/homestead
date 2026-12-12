package records

import (
	"fmt"

	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/store"
)

// maxEraseRecordBytes is the most bytes an erase record's value may hold: it
// has no fields yet, and this leaves room for some.
const maxEraseRecordBytes = 1 << 10

// Erased returns the names of the containers whose Local folders are marked
// for deletion, sorted (the store lists a kind in key order). A record that
// Check refuses is an error naming it.
func Erased(s *store.Store) ([]string, error) {
	return checkedList(s, store.KindErase, CheckedErase)
}

// CheckedErase decodes r, a live erase record, and returns the name of its
// container if it passes Check: a name quadlet.CheckName takes.
func CheckedErase(r store.Record) (string, error) {
	if err := checkEncodedSize(r, maxEraseRecordBytes); err != nil {
		return "", err
	}
	if err := proto.Unmarshal(r.Value, &pb.EraseRecord{}); err != nil {
		return "", fmt.Errorf("decode erase record %q: %w", r.Key.ID, err)
	}
	if err := quadlet.CheckName(r.Key.ID); err != nil {
		return "", fmt.Errorf("records: erase record %q: %w", r.Key.ID, err)
	}
	return r.Key.ID, nil
}

// EraseKey is the store key of the erase record of the container name.
func EraseKey(name string) store.Key {
	return store.Key{Kind: store.KindErase, ID: name}
}

// EraseValue returns the value of an erase record.
func EraseValue() ([]byte, error) {
	value, err := proto.Marshal(&pb.EraseRecord{})
	if err != nil {
		return nil, fmt.Errorf("encode erase record: %w", err)
	}
	return value, nil
}
