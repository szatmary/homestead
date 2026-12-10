// Package store is the cluster's source of truth: versioned records kept in
// bbolt that merge item by item. A record is replaced only by a record that
// Wins against it, so replicas converge whatever order records arrive in.
package store

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"go.etcd.io/bbolt"
	berrors "go.etcd.io/bbolt/errors"

	"github.com/szatmary/homestead/internal/hlc"
)

// Kind names a family of records; each Kind has its own bucket.
type Kind string

const (
	KindNode     Kind = "node"
	KindSecret   Kind = "secret"
	KindKeyWrap  Kind = "keywrap"
	KindToken    Kind = "token"
	KindSession  Kind = "session"
	KindSetting  Kind = "setting"
	KindWorkload Kind = "workload"
	// KindAssignment is the kind of a container's assignment: the nodes it
	// runs on, stored under its name and written only by the leader.
	KindAssignment Kind = "assignment"
)

var kinds = []Kind{KindNode, KindSecret, KindKeyWrap, KindToken, KindSession, KindSetting, KindWorkload, KindAssignment}

// ErrSuperseded is returned by Put and Delete when the stored record wins
// against the new one, because it is sticky or carries a later stamp.
var ErrSuperseded = errors.New("store: existing record wins")

// ErrClosed is returned by every read and write of a store that has been
// closed.
var ErrClosed = errors.New("store: the store is closed")

// openTimeout bounds the wait for bbolt's file lock, so a store held open by
// another process is an error rather than a hang.
const openTimeout = 5 * time.Second

// Key identifies a record.
type Key struct {
	Kind Kind
	ID   string
}

// Record is one versioned entry. A Deleted record is a marker: it keeps the
// key's stamp so older writes cannot resurrect the value.
type Record struct {
	Key     Key
	Value   []byte
	Stamp   hlc.Stamp
	Deleted bool
	Sticky  bool
}

// DigestEntry summarises a record for comparing stores without its value.
type DigestEntry struct {
	Key    Key
	Stamp  hlc.Stamp
	Sticky bool
}

// Store holds records on disk. It is safe for concurrent use.
type Store struct {
	db   *bbolt.DB
	subs subscribers
}

// Open opens the store at path, creating it if absent. It errors, naming path,
// if the file is not a valid store.
func Open(path string) (*Store, error) {
	if err := checkNotTruncated(path); err != nil {
		return nil, fmt.Errorf("open store %s: %w", path, err)
	}
	db, err := bbolt.Open(path, 0o600, &bbolt.Options{Timeout: openTimeout})
	if err != nil {
		return nil, fmt.Errorf("open store %s: %w", path, err)
	}
	s := &Store{db: db}
	if err := s.ensureBuckets(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open store %s: %w", path, err)
	}
	return s, nil
}

// Close stops all subscriptions and closes the file.
func (s *Store) Close() error {
	s.subs.cancelAll()
	return s.db.Close()
}

// view runs fn in a read transaction. On a closed store it returns ErrClosed.
func (s *Store) view(fn func(*bbolt.Tx) error) error { return closedAs(s.db.View(fn)) }

// update runs fn in a write transaction. On a closed store it returns
// ErrClosed.
func (s *Store) update(fn func(*bbolt.Tx) error) error { return closedAs(s.db.Update(fn)) }

// closedAs returns ErrClosed for bbolt's error for a closed database, and err
// otherwise.
func closedAs(err error) error {
	if errors.Is(err, berrors.ErrDatabaseNotOpen) {
		return ErrClosed
	}
	return err
}

// ensureBuckets creates the bucket of each kind, and the metadata bucket,
// that the file does not hold yet.
func (s *Store) ensureBuckets() error {
	names := [][]byte{metaBucket}
	for _, k := range kinds {
		names = append(names, []byte(k))
	}
	return s.update(func(tx *bbolt.Tx) error {
		for _, name := range names {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return fmt.Errorf("create bucket %q: %w", name, err)
			}
		}
		return nil
	})
}

// Get returns the live record at k; ok is false if k is absent or deleted.
func (s *Store) Get(k Key) (Record, bool, error) {
	rec, ok, err := s.Lookup(k)
	if err != nil || !ok || rec.Deleted {
		return Record{}, false, err
	}
	return rec, true, nil
}

// Lookup returns the record at k, live or a deletion marker; ok is false if
// k is absent. Unlike Get, it tells a key that was deleted from one that
// never held a record.
func (s *Store) Lookup(k Key) (Record, bool, error) {
	var rec Record
	var found bool
	err := s.view(func(tx *bbolt.Tx) error {
		b, err := bucket(tx, k.Kind)
		if err != nil {
			return err
		}
		raw := b.Get([]byte(k.ID))
		if raw == nil {
			return nil
		}
		if rec, err = decode(k, raw); err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil || !found {
		return Record{}, false, err
	}
	return rec, true, nil
}

// List returns the live records of kind.
func (s *Store) List(kind Kind) ([]Record, error) {
	var out []Record
	err := s.view(func(tx *bbolt.Tx) error {
		return scanKind(tx, kind, func(r Record) error {
			if !r.Deleted {
				out = append(out, r)
			}
			return nil
		})
	})
	return out, err
}

// Put writes value at k with a fresh stamp from c. It returns ErrSuperseded
// if the stored record wins, for instance because it is sticky.
func (s *Store) Put(c *hlc.Clock, k Key, value []byte, sticky bool) (Record, error) {
	return s.writeLocal(Record{Key: k, Value: value, Stamp: c.Now(), Sticky: sticky})
}

// Delete writes a Deleted marker at k with a fresh stamp from c.
func (s *Store) Delete(c *hlc.Clock, k Key) (Record, error) {
	return s.writeLocal(Record{Key: k, Stamp: c.Now(), Deleted: true})
}

func (s *Store) writeLocal(r Record) (Record, error) {
	stored, err := s.write([]Record{r})
	if err != nil {
		return Record{}, err
	}
	if len(stored) == 0 {
		return Record{}, fmt.Errorf("%w: %s/%s", ErrSuperseded, r.Key.Kind, r.Key.ID)
	}
	return r, nil
}

// Digest returns an entry for every record, markers included.
func (s *Store) Digest() ([]DigestEntry, error) {
	var out []DigestEntry
	err := s.scanAll(func(r Record) error {
		out = append(out, DigestEntry{Key: r.Key, Stamp: r.Stamp, Sticky: r.Sticky})
		return nil
	})
	return out, err
}

// Latest returns the newest stamp of any record, or the zero Stamp if empty.
func (s *Store) Latest() (hlc.Stamp, error) {
	var latest hlc.Stamp
	err := s.scanAll(func(r Record) error {
		if r.Stamp.Compare(latest) > 0 {
			latest = r.Stamp
		}
		return nil
	})
	return latest, err
}

// Replace makes recs, records received from another node, the whole of the
// store, in one transaction: a crash leaves the store as it was or as recs
// make it, never empty between the two. It checks recs as ApplyBatch does,
// before anything changes: a record of unknown kind, or a latest stamp more
// than hlc.MaxDrift ahead of c, is an error, and the store and c are left as
// they were. Of two records of recs at one key, the one that Wins is kept.
//
// The store then holds only another node's records, so in the same
// transaction Replace sets the merge mark to c's latest stamp, which has
// observed recs: every record up to it is one a peer holds, and c stamps
// every later write after it.
//
// Once the transaction commits, it announces the records it stored to
// subscribers, in batch order. It announces nothing of the records it
// removed: a subscriber that keeps state from the store must load it again.
func (s *Store) Replace(c *hlc.Clock, recs []Record) error {
	if err := observeBatch(c, recs); err != nil {
		return err
	}
	var stored []Record
	err := s.update(func(tx *bbolt.Tx) error {
		for _, k := range kinds {
			if err := tx.DeleteBucket([]byte(k)); err != nil {
				return fmt.Errorf("delete bucket %q: %w", k, err)
			}
			if _, err := tx.CreateBucket([]byte(k)); err != nil {
				return fmt.Errorf("create bucket %q: %w", k, err)
			}
		}
		var err error
		if stored, err = putWinners(tx, recs); err != nil {
			return err
		}
		return putMergeMark(tx, c.Latest())
	})
	if err != nil {
		return err
	}
	s.announce(stored)
	return nil
}

func (s *Store) scanAll(fn func(Record) error) error {
	return s.view(func(tx *bbolt.Tx) error {
		for _, k := range kinds {
			if err := scanKind(tx, k, fn); err != nil {
				return err
			}
		}
		return nil
	})
}

func scanKind(tx *bbolt.Tx, kind Kind, fn func(Record) error) error {
	b, err := bucket(tx, kind)
	if err != nil {
		return err
	}
	return b.ForEach(func(id, raw []byte) error {
		r, err := decode(Key{Kind: kind, ID: string(id)}, raw)
		if err != nil {
			return err
		}
		return fn(r)
	})
}

// CheckKind returns an error naming kind unless it is one of the store's kinds.
func CheckKind(kind Kind) error {
	if !slices.Contains(kinds, kind) {
		return fmt.Errorf("store: unknown record kind %q", kind)
	}
	return nil
}

// bucket returns kind's bucket, which Open creates for every known kind.
func bucket(tx *bbolt.Tx, kind Kind) (*bbolt.Bucket, error) {
	if err := CheckKind(kind); err != nil {
		return nil, err
	}
	b := tx.Bucket([]byte(kind))
	if b == nil {
		return nil, fmt.Errorf("store: bucket for record kind %q is missing from the file", kind)
	}
	return b, nil
}

// On disk a record is a fixed header followed by the value: its stamp, then
// its flags (1), then the value. A stamp is wall (8, big endian) | counter
// (4) | node (16).
const (
	stampSize   = 8 + 4 + 16
	headerSize  = stampSize + 1
	flagDeleted = 1 << 0
	flagSticky  = 1 << 1
)

func encode(r Record) []byte {
	buf := make([]byte, headerSize, headerSize+len(r.Value))
	putStamp(buf, r.Stamp)
	if r.Deleted {
		buf[stampSize] |= flagDeleted
	}
	if r.Sticky {
		buf[stampSize] |= flagSticky
	}
	return append(buf, r.Value...)
}

// decode copies out of raw, which bbolt only keeps valid for the transaction.
func decode(k Key, raw []byte) (Record, error) {
	if len(raw) < headerSize {
		return Record{}, fmt.Errorf("store: record %s/%s is %d bytes, shorter than the %d byte header", k.Kind, k.ID, len(raw), headerSize)
	}
	r := Record{
		Key:     k,
		Stamp:   readStamp(raw),
		Deleted: raw[stampSize]&flagDeleted != 0,
		Sticky:  raw[stampSize]&flagSticky != 0,
	}
	if value := raw[headerSize:]; len(value) > 0 {
		r.Value = append([]byte(nil), value...)
	}
	return r, nil
}

// putStamp writes s into buf's first stampSize bytes.
func putStamp(buf []byte, s hlc.Stamp) {
	binary.BigEndian.PutUint64(buf[0:8], uint64(s.Wall))
	binary.BigEndian.PutUint32(buf[8:12], s.Counter)
	copy(buf[12:stampSize], s.Node[:])
}

// readStamp reads the stamp in raw's first stampSize bytes.
func readStamp(raw []byte) hlc.Stamp {
	return hlc.Stamp{
		Wall:    int64(binary.BigEndian.Uint64(raw[0:8])),
		Counter: binary.BigEndian.Uint32(raw[8:12]),
		Node:    uuid.UUID(raw[12:stampSize]),
	}
}
