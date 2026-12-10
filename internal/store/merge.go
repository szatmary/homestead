package store

import (
	"fmt"

	"go.etcd.io/bbolt"

	"github.com/szatmary/homestead/internal/hlc"
)

// Wins reports whether a replaces b: a sticky record beats a non-sticky one,
// otherwise the later stamp wins. Equal records do not replace each other.
func Wins(a, b Record) bool {
	if a.Sticky != b.Sticky {
		return a.Sticky
	}
	return a.Stamp.Compare(b.Stamp) > 0
}

// ApplyBatch merges a batch of records received from another node, whole or
// not at all:
//  1. It checks each record's kind, and observes the batch's latest stamp on
//     c. A record of unknown kind, or a latest stamp more than hlc.MaxDrift
//     ahead of c (hlc.ErrFuture), refuses the whole batch before anything is
//     written, and leaves c as it was. The latest stamp is the furthest
//     ahead, so if c accepts it, c accepts every stamp of the batch.
//  2. It stores, in one transaction, each record that wins against the
//     record it would replace, which may be an earlier record of the batch.
//  3. Once that transaction commits, it announces the stored records to
//     subscribers, in batch order.
//
// An empty batch changes nothing, and opens no transaction: a merge with
// nothing to take is common, and a write transaction syncs the disk.
func (s *Store) ApplyBatch(c *hlc.Clock, recs []Record) error {
	if len(recs) == 0 {
		return nil
	}
	if err := observeBatch(c, recs); err != nil {
		return err
	}
	_, err := s.write(recs)
	return err
}

// observeBatch is step 1 of ApplyBatch: it checks each record's kind, and
// observes the batch's latest stamp on c. An empty batch has the zero stamp
// as its latest, which observes nothing.
func observeBatch(c *hlc.Clock, recs []Record) error {
	var latest Record
	for _, r := range recs {
		if err := CheckKind(r.Key.Kind); err != nil {
			return fmt.Errorf("apply %s/%s: %w", r.Key.Kind, r.Key.ID, err)
		}
		if r.Stamp.Compare(latest.Stamp) > 0 {
			latest = r
		}
	}
	if err := c.Observe(latest.Stamp); err != nil {
		return fmt.Errorf("apply %s/%s: %w", latest.Key.Kind, latest.Key.ID, err)
	}
	return nil
}

// write stores, in one transaction, each of recs that wins against the record
// it would replace, and once that commits announces the stored records to
// subscribers in order. It returns the records it stored. Those, and what
// it announces, are recs as given: plain, whatever the store keeps.
func (s *Store) write(recs []Record) ([]Record, error) {
	var stored []Record
	err := s.updateSealing(func(tx *bbolt.Tx, sl Sealer) error {
		var err error
		stored, err = putWinners(tx, sl, recs)
		return err
	})
	if err != nil {
		return nil, err
	}
	s.announce(stored)
	return stored, nil
}

// putWinners puts in tx, in order, each of recs that wins against the record
// at its key, sealing with sl as encode does, and returns those it put.
func putWinners(tx *bbolt.Tx, sl Sealer, recs []Record) ([]Record, error) {
	var stored []Record
	for _, r := range recs {
		won, err := putIfWins(tx, sl, r)
		if err != nil {
			return nil, err
		}
		if won {
			stored = append(stored, r)
		}
	}
	return stored, nil
}

// announce announces recs, just committed, to subscribers, in order.
func (s *Store) announce(recs []Record) {
	for _, r := range recs {
		s.subs.publish(r)
	}
}

// putIfWins puts r in tx, sealing with sl as encode does, if it wins against
// the record at its key, and reports whether it did. Which wins is the
// headers' to say, so it opens no value: a record replaces a sealed one with
// no sealer set. When r replaces a record that keeps plain a value sl seals,
// that value stays in a free page of the file, so putIfWins sets the
// compaction mark in tx as well.
func putIfWins(tx *bbolt.Tx, sl Sealer, r Record) (bool, error) {
	b, err := bucket(tx, r.Key.Kind)
	if err != nil {
		return false, err
	}
	var freesPlain bool
	if raw := b.Get([]byte(r.Key.ID)); raw != nil {
		current, sealed, err := readHeader(r.Key, raw)
		if err != nil {
			return false, err
		}
		if !Wins(r, current) {
			return false, nil
		}
		freesPlain = keepsPlain(sl, current, sealed)
	}
	if err := put(b, sl, r); err != nil {
		return false, err
	}
	if freesPlain {
		if err := setMark(tx, compactionMarkKey); err != nil {
			return false, err
		}
	}
	return true, nil
}

// put keeps r in b, its kind's bucket, as encode makes it with sl.
func put(b *bbolt.Bucket, sl Sealer, r Record) error {
	raw, err := encode(sl, r)
	if err != nil {
		return err
	}
	if err := b.Put([]byte(r.Key.ID), raw); err != nil {
		return fmt.Errorf("store %s/%s: %w", r.Key.Kind, r.Key.ID, err)
	}
	return nil
}

// NewerThan returns our records that win against the remote digest or that the
// remote lacks, markers included. It returns them plain, for the wire: it
// opens the value of each it returns, and of no other.
func (s *Store) NewerThan(remote []DigestEntry) ([]Record, error) {
	theirs := make(map[Key]Record, len(remote))
	for _, e := range remote {
		theirs[e.Key] = Record{Key: e.Key, Stamp: e.Stamp, Sticky: e.Sticky}
	}
	var out []Record
	err := s.viewSealing(func(tx *bbolt.Tx, sl Sealer) error {
		return forEachRecord(tx, func(k Key, raw []byte) error {
			r, _, err := readHeader(k, raw)
			if err != nil {
				return err
			}
			if other, ok := theirs[k]; ok && !Wins(r, other) {
				return nil
			}
			if r, err = decode(sl, k, raw); err != nil {
				return err
			}
			out = append(out, r)
			return nil
		})
	})
	return out, err
}
