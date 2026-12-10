package store

import (
	"errors"
	"fmt"

	"go.etcd.io/bbolt"
)

// Sealer seals and opens the values the store keeps. Sealable says which
// keys' values it seals; a value is opened only if its header says sealed.
//
// Only what the store keeps is sealed; what it gives out, to a reader, a
// subscriber or a peer, is plain. Seal and Open must neither change the
// bytes they are given nor keep them: Seal's are the caller's record, and
// Open's are bbolt's, valid only during the call.
type Sealer interface {
	Sealable(k Key) bool
	Seal(k Key, plain []byte) ([]byte, error)
	Open(k Key, sealed []byte) ([]byte, error)
}

// ErrNoSealer is returned for a sealed value read with no sealer set, and by
// SealInPlace with none to seal with.
var ErrNoSealer = errors.New("store: the value is sealed, and this node holds no key to open it")

// errNoSealerToSealWith is SealInPlace's ErrNoSealer.
var errNoSealerToSealWith = fmt.Errorf("store: no sealer is set to seal the store in place with: %w", ErrNoSealer)

// SetSealer sets sl as the sealer the store seals the values it writes with,
// and opens the sealed values it reads with, in each transaction that begins
// after it, a call already waiting to begin its transaction included; nil
// removes it. A value already kept stays as it is: SealInPlace seals those
// still plain. It is safe to call while the store is read and written.
func (s *Store) SetSealer(sl Sealer) {
	if sl == nil {
		s.sealer.Store(nil)
		return
	}
	s.sealer.Store(&sl)
}

// Sealing reports whether a sealer is set.
func (s *Store) Sealing() bool { return s.loadSealer() != nil }

// loadSealer returns the sealer set, or nil if none is.
func (s *Store) loadSealer() Sealer {
	if p := s.sealer.Load(); p != nil {
		return *p
	}
	return nil
}

// FirstSealed returns the key of the first record, kind by kind, whose
// value the store keeps sealed, and ok false if it keeps none so. It reads
// the headers alone, so it opens no value, and needs no sealer: it is how a
// node that holds no key to open its store with learns that it needs one.
func (s *Store) FirstSealed() (k Key, ok bool, err error) {
	err = s.view(func(tx *bbolt.Tx) error {
		return forEachRecord(tx, func(key Key, raw []byte) error {
			if ok {
				return nil
			}
			_, sealed, err := readHeader(key, raw)
			if sealed {
				k, ok = key, true
			}
			return err
		})
	})
	if err != nil {
		return Key{}, false, err
	}
	return k, ok, nil
}

// errNothingToSeal is what SealInPlace's transaction returns when it has
// nothing to write, so that bbolt rolls the transaction back: a rolled back
// transaction writes nothing, where a committed one, even of no change,
// writes the file's meta page and syncs the disk.
var errNothingToSeal = errors.New("store: no value is kept plain to seal")

// SealInPlace seals, with the sealer set, the value of every live record
// that the sealer seals and that is still kept plain, and returns how many
// it sealed. Sealing in place is no edit: each record keeps its stamp and
// flags, so the digest is unchanged and a sealed copy still compares equal
// to a plain one, and it announces nothing, so nothing replicates it.
//
// It looks for the values and seals them in one write transaction, which
// uses the sealer set as it begins (updateSealing) and returns ErrNoSealer
// if none is set. A write transaction waits for the one under way, so it
// sees the value a write that began before the sealer was set keeps plain.
// When it seals a value, it sets the compaction mark in that transaction
// too: the plain value stays in a free page of the file, which Compact
// drops.
//
// The first SealInPlace on a store sets the compaction mark whatever it
// seals, and the sealed mark with it (mark.go): the plain values of records
// removed before then may still be in free pages, though no live record
// keeps one. A later one that finds nothing to seal, as it does in most
// stores each time a node looks, rolls back, and writes nothing.
func (s *Store) SealInPlace() (int, error) {
	var sealed int
	err := s.updateSealing(func(tx *bbolt.Tx, sl Sealer) error {
		if sl == nil {
			return errNoSealerToSealWith
		}
		sealedBefore, err := markSet(tx, sealedMarkKey)
		if err != nil {
			return err
		}
		plain, err := keptPlain(tx, sl)
		if err != nil {
			return err
		}
		if len(plain) == 0 && sealedBefore {
			return errNothingToSeal
		}
		// bbolt does not allow a bucket to change while it is iterated over,
		// so the values are sealed once the scan is done.
		for _, r := range plain {
			b, err := bucket(tx, r.Key.Kind)
			if err != nil {
				return err
			}
			if err := put(b, sl, r); err != nil {
				return err
			}
		}
		sealed = len(plain)
		if !sealedBefore {
			if err := setMark(tx, sealedMarkKey); err != nil {
				return err
			}
		}
		return setMark(tx, compactionMarkKey)
	})
	if errors.Is(err, errNothingToSeal) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return sealed, nil
}

// keptPlain returns the live records in tx that sl seals and whose values
// are kept plain, with their values.
func keptPlain(tx *bbolt.Tx, sl Sealer) ([]Record, error) {
	var plain []Record
	err := forEachKeptPlain(tx, sl, func(k Key, raw []byte) error {
		r, err := decode(sl, k, raw)
		if err != nil {
			return err
		}
		plain = append(plain, r)
		return nil
	})
	return plain, err
}

// forEachKeptPlain calls fn with the key and the stored bytes of every live
// record in tx that keeps plain a value sl seals, kind by kind. With no
// sealer, no value is one it seals. raw is bbolt's: it is valid only for the
// transaction.
func forEachKeptPlain(tx *bbolt.Tx, sl Sealer, fn func(k Key, raw []byte) error) error {
	if sl == nil {
		return nil
	}
	return forEachRecord(tx, func(k Key, raw []byte) error {
		r, sealed, err := readHeader(k, raw)
		if err != nil {
			return err
		}
		if !keepsPlain(sl, r, sealed) {
			return nil
		}
		return fn(k, raw)
	})
}

// keepsPlain reports whether r, as its header has it, with sealed from the
// header too, is a live record that keeps plain a value sl seals: one
// SealInPlace seals, and which, once a write replaces it, stays in a free
// page of the file until Compact drops it. With no sealer, none is.
func keepsPlain(sl Sealer, r Record, sealed bool) bool {
	return sl != nil && !sealed && !r.Deleted && sl.Sealable(r.Key)
}
