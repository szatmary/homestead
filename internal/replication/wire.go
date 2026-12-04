package replication

import (
	"errors"
	"fmt"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/hlc"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/store"
)

// ToProto returns the wire form of r.
func ToProto(r store.Record) *pb.Record {
	return &pb.Record{
		Kind:    string(r.Key.Kind),
		Id:      r.Key.ID,
		Value:   r.Value,
		Stamp:   encodeStamp(r.Stamp),
		Deleted: r.Deleted,
		Sticky:  r.Sticky,
	}
}

// FromProto returns the record that m carries. It is an error, naming the
// record and what is wrong, if m has an unknown kind, an empty id, no stamp,
// the zero stamp or a stamp whose node is the nil UUID, a value on a deleted
// record, stickiness that records.CheckSticky refuses, or node-record content
// that records.CheckNodeRecord refuses.
func FromProto(m *pb.Record) (store.Record, error) {
	r, err := fromProto(m)
	if err != nil {
		return store.Record{}, fmt.Errorf("replication: %w", err)
	}
	return r, nil
}

func fromProto(m *pb.Record) (store.Record, error) {
	key, err := decodeKey(m.GetKind(), m.GetId())
	if err != nil {
		return store.Record{}, err
	}
	stamp, err := decodeStamp(m.GetStamp())
	if err != nil {
		return store.Record{}, fmt.Errorf("%s: %w", describe(key), err)
	}
	if m.GetDeleted() && len(m.GetValue()) > 0 {
		return store.Record{}, fmt.Errorf("%s is deleted but carries a value", describe(key))
	}
	r := store.Record{Key: key, Stamp: stamp, Deleted: m.GetDeleted(), Sticky: m.GetSticky()}
	if len(m.GetValue()) > 0 {
		r.Value = m.GetValue() // as the store does, keep an empty value as nil
	}
	if err := records.CheckSticky(r); err != nil {
		return store.Record{}, err
	}
	if err := records.CheckNodeRecord(r); err != nil {
		return store.Record{}, err
	}
	return r, nil
}

// encodeRecords returns the wire form of recs.
func encodeRecords(recs []store.Record) []*pb.Record {
	out := make([]*pb.Record, len(recs))
	for i, r := range recs {
		out[i] = ToProto(r)
	}
	return out
}

// decodeRecords returns the records that ms carry, or the error for the first
// one that FromProto refuses: one malformed record refuses the whole batch.
func decodeRecords(ms []*pb.Record) ([]store.Record, error) {
	out := make([]store.Record, len(ms))
	for i, m := range ms {
		r, err := fromProto(m)
		if err != nil {
			return nil, err
		}
		out[i] = r
	}
	return out, nil
}

// encodeDigest returns the wire form of d.
func encodeDigest(d []store.DigestEntry) []*pb.DigestEntry {
	out := make([]*pb.DigestEntry, len(d))
	for i, e := range d {
		out[i] = &pb.DigestEntry{Kind: string(e.Key.Kind), Id: e.Key.ID, Stamp: encodeStamp(e.Stamp), Sticky: e.Sticky}
	}
	return out
}

// decodeDigest returns the digest that ms carry. An entry with an unknown
// kind, an empty id, or a stamp that no write carries is an error naming it.
func decodeDigest(ms []*pb.DigestEntry) ([]store.DigestEntry, error) {
	out := make([]store.DigestEntry, len(ms))
	for i, m := range ms {
		key, err := decodeKey(m.GetKind(), m.GetId())
		if err != nil {
			return nil, fmt.Errorf("digest entry: %w", err)
		}
		stamp, err := decodeStamp(m.GetStamp())
		if err != nil {
			return nil, fmt.Errorf("digest entry for %s: %w", describe(key), err)
		}
		out[i] = store.DigestEntry{Key: key, Stamp: stamp, Sticky: m.GetSticky()}
	}
	return out, nil
}

// decodeKey returns the key of the record of kind with id: kind must be a
// store kind, and id must not be empty.
func decodeKey(kind, id string) (store.Key, error) {
	if err := store.CheckKind(store.Kind(kind)); err != nil {
		return store.Key{}, fmt.Errorf("record %q: %w", id, err)
	}
	if id == "" {
		return store.Key{}, fmt.Errorf("a %s record has an empty id", kind)
	}
	return store.Key{Kind: store.Kind(kind), ID: id}, nil
}

// describe names the record at k in an error.
func describe(k store.Key) string {
	return fmt.Sprintf("%s record %q", k.Kind, k.ID)
}

func encodeStamp(s hlc.Stamp) *pb.Stamp {
	return &pb.Stamp{Wall: s.Wall, Counter: s.Counter, Node: s.Node[:]}
}

// decodeStamp returns the stamp that m carries, which must be one a write
// carries: neither the zero stamp nor one whose node is the nil UUID.
func decodeStamp(m *pb.Stamp) (hlc.Stamp, error) {
	if m == nil {
		return hlc.Stamp{}, errors.New("no stamp")
	}
	node, err := uuid.FromBytes(m.GetNode())
	if err != nil {
		return hlc.Stamp{}, fmt.Errorf("stamp node: %w", err)
	}
	s := hlc.Stamp{Wall: m.GetWall(), Counter: m.GetCounter(), Node: node}
	switch {
	case s.IsZero():
		return hlc.Stamp{}, errors.New("the zero stamp, which no write carries")
	case node == uuid.Nil:
		return hlc.Stamp{}, errors.New("stamp node is the nil UUID, which names no node")
	}
	return s, nil
}
