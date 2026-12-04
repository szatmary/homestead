package store

import (
	"fmt"

	"go.etcd.io/bbolt"

	"github.com/szatmary/homestead/internal/hlc"
)

// The merge mark is the store's own metadata, kept beside its records in a
// bucket of its own: it is never a record, so it is in no digest, is never
// replicated or merged, and goes when the store's file is deleted. It is the
// stamp, of the clock of the node that holds the store, up to which a peer is
// known to hold every record that node wrote to the store: the node advances
// it after each merge with a peer that succeeds (AdvanceMergeMark), and
// Replace sets it, since a replaced store holds only a peer's records.
//
// A store with no mark has the zero stamp: its node never merged with a peer,
// so every record it wrote counts as held by none, which is right for a node
// that never reached one. A store made before the mark existed has none
// either; none was ever shipped.

var (
	// metaBucket holds the store's own metadata. Its name is no Kind.
	metaBucket   = []byte("store-meta")
	mergeMarkKey = []byte("merge-mark")
)

// MergeMark returns the store's merge mark, or the zero stamp if none is set.
func (s *Store) MergeMark() (hlc.Stamp, error) {
	var mark hlc.Stamp
	err := s.view(func(tx *bbolt.Tx) error {
		var err error
		mark, err = mergeMarkIn(tx)
		return err
	})
	return mark, err
}

// AdvanceMergeMark moves the store's merge mark up to m, and leaves a mark
// at or after m as it is. A mark that does not move writes nothing, and opens
// no write transaction, which would sync the disk.
func (s *Store) AdvanceMergeMark(m hlc.Stamp) error {
	if current, err := s.MergeMark(); err != nil || m.Compare(current) <= 0 {
		return err
	}
	return s.update(func(tx *bbolt.Tx) error {
		current, err := mergeMarkIn(tx)
		if err != nil || m.Compare(current) <= 0 { // another advance went further
			return err
		}
		return putMergeMark(tx, m)
	})
}

// mergeMarkIn reads the merge mark in tx: the zero stamp if none is set.
func mergeMarkIn(tx *bbolt.Tx) (hlc.Stamp, error) {
	b, err := meta(tx)
	if err != nil {
		return hlc.Stamp{}, err
	}
	raw := b.Get(mergeMarkKey)
	if raw == nil {
		return hlc.Stamp{}, nil
	}
	if len(raw) != stampSize {
		return hlc.Stamp{}, fmt.Errorf("store: the merge mark is %d bytes, not the %d of a stamp", len(raw), stampSize)
	}
	return readStamp(raw), nil
}

// putMergeMark sets the merge mark in tx to m.
func putMergeMark(tx *bbolt.Tx, m hlc.Stamp) error {
	b, err := meta(tx)
	if err != nil {
		return err
	}
	buf := make([]byte, stampSize)
	putStamp(buf, m)
	if err := b.Put(mergeMarkKey, buf); err != nil {
		return fmt.Errorf("store: write the merge mark: %w", err)
	}
	return nil
}

// meta returns the store's metadata bucket, which Open creates.
func meta(tx *bbolt.Tx) (*bbolt.Bucket, error) {
	b := tx.Bucket(metaBucket)
	if b == nil {
		return nil, fmt.Errorf("store: the bucket %q is missing from the file", metaBucket)
	}
	return b, nil
}
