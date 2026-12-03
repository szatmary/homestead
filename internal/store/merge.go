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

// Apply merges a record received from another node: it observes the stamp on c
// (returning hlc.ErrFuture, storing nothing, if it is too far ahead) and
// stores r if it wins against the current record. It reports whether r was
// stored. A record of unknown kind is an error before its stamp is observed,
// so it never advances c.
func (s *Store) Apply(c *hlc.Clock, r Record) (bool, error) {
	if err := CheckKind(r.Key.Kind); err != nil {
		return false, fmt.Errorf("apply %s/%s: %w", r.Key.Kind, r.Key.ID, err)
	}
	if err := c.Observe(r.Stamp); err != nil {
		return false, fmt.Errorf("apply %s/%s: %w", r.Key.Kind, r.Key.ID, err)
	}
	return s.write(r)
}

// write stores r if it wins against the current record and, once committed,
// announces it to subscribers.
func (s *Store) write(r Record) (bool, error) {
	var applied bool
	err := s.db.Update(func(tx *bbolt.Tx) error {
		b, err := bucket(tx, r.Key.Kind)
		if err != nil {
			return err
		}
		if raw := b.Get([]byte(r.Key.ID)); raw != nil {
			current, err := decode(r.Key, raw)
			if err != nil {
				return err
			}
			if !Wins(r, current) {
				return nil
			}
		}
		applied = true
		return b.Put([]byte(r.Key.ID), encode(r))
	})
	if err != nil || !applied {
		return false, err
	}
	s.subs.publish(r)
	return true, nil
}

// NewerThan returns our records that win against the remote digest or that the
// remote lacks, markers included.
func (s *Store) NewerThan(remote []DigestEntry) ([]Record, error) {
	theirs := make(map[Key]Record, len(remote))
	for _, e := range remote {
		theirs[e.Key] = Record{Key: e.Key, Stamp: e.Stamp, Sticky: e.Sticky}
	}
	var out []Record
	err := s.scanAll(func(r Record) error {
		if other, ok := theirs[r.Key]; !ok || Wins(r, other) {
			out = append(out, r)
		}
		return nil
	})
	return out, err
}
