package records

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/store"
)

// maxEraseRecordBytes is the most bytes an erase record's value may hold: it
// has one field, and this leaves room for some.
const maxEraseRecordBytes = 1 << 10

// Erase is a mark that has every node delete its Local folders of a removed
// container: of the container Name created at Created. A container made
// again under the name is a creation of its own, whose folders no earlier
// mark deletes.
type Erase struct {
	Name    string
	Created time.Time
}

// Erased returns the marks of the erase records, in key order. A record that
// Check refuses is an error naming it.
func Erased(s *store.Store) ([]Erase, error) {
	return checkedList(s, store.KindErase, CheckedErase)
}

// CheckedErase decodes r, a live erase record, and returns its mark if it
// passes Check: its key names a container's name, which quadlet.CheckName
// takes, and the creation its value names, as EraseKey does.
func CheckedErase(r store.Record) (Erase, error) {
	if err := checkEncodedSize(r, maxEraseRecordBytes); err != nil {
		return Erase{}, err
	}
	var rec pb.EraseRecord
	if err := proto.Unmarshal(r.Value, &rec); err != nil {
		return Erase{}, fmt.Errorf("decode erase record %q: %w", r.Key.ID, err)
	}
	if err := checkErase(r.Key.ID, &rec); err != nil {
		return Erase{}, fmt.Errorf("records: erase record %q: %w", r.Key.ID, err)
	}
	name, _, _ := strings.Cut(r.Key.ID, "@")
	return Erase{Name: name, Created: rec.GetCreated().AsTime()}, nil
}

// checkErase returns why id, the key of an erase record, and rec, its value,
// break Check's rules, or nil.
func checkErase(id string, rec *pb.EraseRecord) error {
	name, _, ok := strings.Cut(id, "@")
	if !ok {
		return errors.New("its key names no creation")
	}
	if err := quadlet.CheckName(name); err != nil {
		return err
	}
	if err := rec.GetCreated().CheckValid(); err != nil {
		return fmt.Errorf("its created time: %w", err)
	}
	if want := EraseKey(name, rec.GetCreated().AsTime()).ID; id != want {
		return fmt.Errorf("its key isn't %q, as its created time gives it", want)
	}
	return nil
}

// EraseKey is the store key of the erase record of the container name
// created at created.
func EraseKey(name string, created time.Time) store.Key {
	return store.Key{Kind: store.KindErase, ID: name + "@" + strconv.FormatInt(created.UnixNano(), 10)}
}

// EraseValue returns the value of the erase record of a container created at
// created.
func EraseValue(created time.Time) ([]byte, error) {
	value, err := proto.Marshal(&pb.EraseRecord{Created: timestamppb.New(created)})
	if err != nil {
		return nil, fmt.Errorf("encode erase record: %w", err)
	}
	return value, nil
}
