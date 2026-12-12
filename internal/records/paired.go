package records

import (
	"errors"
	"fmt"
	"path"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/store"
)

// maxPairedRecordBytes is the most bytes a paired record's value may hold:
// it lists paths of one file, so the largest file's size, and room for its
// other fields.
const maxPairedRecordBytes = quadlet.MaxFileBytes + 1024

// Paired is a live paired storage record: one container's folders on one
// node.
type Paired struct {
	ID        uuid.UUID
	Rec       *pb.PairedRecord
	Stamp     hlc.Stamp
	Container string
	Node      uuid.UUID
	Created   []string // the container paths whose folders exist
	Erase     bool     // the user asked for its data to go
}

// PairedRecords returns every live paired record, in key order. A record
// that Check refuses is an error naming it.
func PairedRecords(s *store.Store) ([]Paired, error) {
	return checkedList(s, store.KindPaired, CheckedPaired)
}

// CheckedPaired decodes r, a live paired record, and returns it if it passes
// Check.
func CheckedPaired(r store.Record) (Paired, error) {
	if err := checkEncodedSize(r, maxPairedRecordBytes); err != nil {
		return Paired{}, err
	}
	rec := &pb.PairedRecord{}
	if err := proto.Unmarshal(r.Value, rec); err != nil {
		return Paired{}, fmt.Errorf("decode paired record %q: %w", r.Key.ID, err)
	}
	id, node, err := checkPaired(r.Key.ID, rec)
	if err != nil {
		return Paired{}, fmt.Errorf("records: paired record %q: %w", r.Key.ID, err)
	}
	return Paired{ID: id, Rec: rec, Stamp: r.Stamp, Container: rec.GetContainer(), Node: node, Created: rec.GetCreated(), Erase: rec.GetErase()}, nil
}

// checkPaired applies Check's rules of paired records to rec, stored under
// key, and returns its ID and node.
func checkPaired(key string, rec *pb.PairedRecord) (id, node uuid.UUID, err error) {
	id, err = uuid.Parse(key)
	if err != nil || id.String() != key {
		return uuid.Nil, uuid.Nil, errors.New("its ID is not a canonical UUID")
	}
	if err := quadlet.CheckName(rec.GetContainer()); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	node, err = uuid.Parse(rec.GetNodeId())
	if err != nil || node.String() != rec.GetNodeId() || node == uuid.Nil {
		return uuid.Nil, uuid.Nil, fmt.Errorf("its node %q is not a node ID", rec.GetNodeId())
	}
	seen := make(map[string]bool, len(rec.GetCreated()))
	for _, p := range rec.GetCreated() {
		switch {
		case !path.IsAbs(p) || p == "/" || path.Clean(p) != p:
			return uuid.Nil, uuid.Nil, fmt.Errorf("its created path %q is not an absolute, clean path other than /", p)
		case seen[p]:
			return uuid.Nil, uuid.Nil, fmt.Errorf("it lists the created path %q twice", p)
		}
		seen[p] = true
	}
	return id, node, nil
}

// PairedValue returns the value of the paired record stored under id, once
// rec passes Check: the error is Check's, naming the record.
func PairedValue(id uuid.UUID, rec *pb.PairedRecord) ([]byte, error) {
	value, err := proto.Marshal(rec)
	if err != nil {
		return nil, fmt.Errorf("encode paired record %q: %w", id, err)
	}
	if _, err := CheckedPaired(store.Record{Key: store.Key{Kind: store.KindPaired, ID: id.String()}, Value: value}); err != nil {
		return nil, err
	}
	return value, nil
}

// LivePaired returns the record in ps of the container's storage on node
// that is not marked for erasure; ok is false if there is none. A leader
// change before the first record replicated can leave more than one
// (LivePairedCount): the container's is the one with folders made, and of
// those the oldest.
func LivePaired(ps []Paired, container string, node uuid.UUID) (Paired, bool) {
	var best Paired
	found := false
	for _, p := range ps {
		if !p.liveOf(container, node) {
			continue
		}
		if !found || before(p, best) {
			best, found = p, true
		}
	}
	return best, found
}

// LivePairedCount returns how many records in ps of the container's storage
// on node are not marked for erasure: one, or none, but for a leader change's
// doing (LivePaired).
func LivePairedCount(ps []Paired, container string, node uuid.UUID) int {
	n := 0
	for _, p := range ps {
		if p.liveOf(container, node) {
			n++
		}
	}
	return n
}

// liveOf reports whether p is a record of the container's storage on node,
// not marked for erasure.
func (p Paired) liveOf(container string, node uuid.UUID) bool {
	return p.Container == container && p.Node == node && !p.Erase
}

// before reports whether a is the container's record rather than b: it has
// folders made and b none, or, if neither or both do, it is older.
func before(a, b Paired) bool {
	if made := len(a.Created) > 0; made != (len(b.Created) > 0) {
		return made
	}
	return a.Stamp.Compare(b.Stamp) < 0
}

// Kept returns the records in ps that no container uses: each marked for
// erasure, and each other that no workload in ws names through LivePaired.
func Kept(ps []Paired, ws []Workload) []Paired {
	used := make(map[uuid.UUID]bool, len(ws))
	for _, w := range ws {
		if p, ok := LivePaired(ps, w.Name, w.Paired.Node); ok {
			used[p.ID] = true
		}
	}
	var kept []Paired
	for _, p := range ps {
		if p.Erase || !used[p.ID] {
			kept = append(kept, p)
		}
	}
	return kept
}
