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

// SealInPlace seals, with the sealer set, the value of every live record
// that the sealer seals and that is still kept plain, and returns how many
// it sealed. Sealing in place is no edit: each record keeps its stamp and
// flags, so the digest is unchanged and a sealed copy still compares equal
// to a plain one, and it announces nothing, so nothing replicates it.
//
// It seals in one transaction. When it seals a value, it sets the compaction
// mark in that transaction too: the plain value stays in a free page of the
// file, which Compact drops. It looks for a value to seal in a read
// transaction first, so that a store with none, as most are each time a node
// looks, opens no write transaction, which would sync the disk. Each of the
// two transactions uses the sealer set as it begins (viewSealing,
// updateSealing), and returns ErrNoSealer if none is set.
func (s *Store) SealInPlace() (int, error) {
	var found bool
	err := s.viewSealing(func(tx *bbolt.Tx, sl Sealer) error {
		if sl == nil {
			return errNoSealerToSealWith
		}
		plain, err := keptPlain(tx, sl)
		found = len(plain) > 0
		return err
	})
	if err != nil || !found {
		return 0, err
	}
	var sealed int
	err = s.updateSealing(func(tx *bbolt.Tx, sl Sealer) error {
		if sl == nil {
			return errNoSealerToSealWith
		}
		// Again, in this transaction: a write may have come since the look.
		plain, err := keptPlain(tx, sl)
		if err != nil {
			return err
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
		if sealed == 0 {
			return nil
		}
		return putCompactionMark(tx)
	})
	if err != nil {
		return 0, err
	}
	return sealed, nil
}

// keptPlain returns the live records in tx that sl seals and whose values
// are kept plain, with their values.
func keptPlain(tx *bbolt.Tx, sl Sealer) ([]Record, error) {
	var plain []Record
	err := forEachRecord(tx, func(k Key, raw []byte) error {
		r, isSealed, err := readHeader(k, raw)
		if err != nil {
			return err
		}
		if isSealed || r.Deleted || !sl.Sealable(k) {
			return nil
		}
		if r, err = decode(sl, k, raw); err != nil {
			return err
		}
		plain = append(plain, r)
		return nil
	})
	return plain, err
}
