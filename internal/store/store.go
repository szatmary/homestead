// Package store is the cluster's source of truth: versioned records kept in
// bbolt that merge item by item. A record is replaced only by a record that
// Wins against it, so replicas converge whatever order records arrive in.
package store

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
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
	// KindImageState is the kind of what the leader does about a container's
	// image, and what it found out, stored under the container's name and
	// written only by the leader.
	KindImageState Kind = "imagestate"
	// KindErase is the kind of the mark that has a removed container's
	// Local folders, and copies of its Cluster folders, deleted, stored
	// under the container's name.
	KindErase Kind = "erase"
	// KindDevice is the kind of a shared device, stored under the name
	// containers give it in Device= and written only by the leader.
	KindDevice Kind = "device"
	// KindShare is the kind of a share, a folder on a node, that containers'
	// Network folders use, stored under its ID.
	KindShare Kind = "share"
	// KindClusterFolders is the kind of the owner of a container's Cluster folders,
	// stored under the container's name and written only by the leader.
	KindClusterFolders Kind = "synced"
	// KindSSHKey is the kind of a public key that may push and fetch the
	// image recipes, stored under the hex SHA-256 of the key.
	KindSSHKey Kind = "sshkey"
	// KindJob is the kind of a scheduled job: a call the leader makes on a cron
	// schedule, stored under the job's name and written only by the leader.
	KindJob Kind = "job"
	// KindUpdate is the kind of the update of Homestead itself across the
	// cluster, stored under "cluster" and written only by the leader.
	KindUpdate Kind = "update"
)

var kinds = []Kind{KindNode, KindSecret, KindKeyWrap, KindToken, KindSession, KindSetting, KindWorkload, KindAssignment, KindImageState, KindErase, KindDevice, KindShare, KindClusterFolders, KindSSHKey, KindJob, KindUpdate}

// ErrSuperseded is returned by Put, Delete, WriteBatch and Amend when the
// stored record wins against the new one, because it is sticky or carries a
// later stamp.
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

// Store holds records on disk. With a sealer set, it keeps values sealed and
// gives them back plain. It is safe for concurrent use.
type Store struct {
	db   *bbolt.DB
	subs subscribers
	// sealer is the Sealer SetSealer set, nil if none is. Each transaction
	// that reads or writes values loads it once, as the transaction begins
	// (viewSealing, updateSealing), so that no transaction mixes two sealers,
	// and none uses a sealer older than the transaction.
	sealer atomic.Pointer[Sealer]
}

// Open opens the store at path, creating it if absent. It errors, naming path,
// if the file is not a valid store.
func Open(path string) (*Store, error) {
	db, err := openFile(path, false)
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

// openFile opens the bbolt file at path, read-only if readOnly, creating it
// if absent and not readOnly. It refuses a truncated file first, which bbolt
// would read past the end of.
func openFile(path string, readOnly bool) (*bbolt.DB, error) {
	if err := checkNotTruncated(path); err != nil {
		return nil, err
	}
	return bbolt.Open(path, 0o600, &bbolt.Options{Timeout: openTimeout, ReadOnly: readOnly})
}

// Close stops all subscriptions and closes the file. Closing a store that is
// closed already does nothing.
func (s *Store) Close() error {
	s.subs.cancelAll()
	return s.db.Close()
}

// beforeTx runs as each transaction of a store is about to begin, before
// bbolt opens it, and so before a write waits for bbolt's writer lock. It
// does nothing; a test replaces it to hold a call there.
var beforeTx = func() {}

// view runs fn in a read transaction. On a closed store it returns ErrClosed.
func (s *Store) view(fn func(*bbolt.Tx) error) error {
	beforeTx()
	return closedAs(s.db.View(fn))
}

// update runs fn in a write transaction. On a closed store it returns
// ErrClosed.
func (s *Store) update(fn func(*bbolt.Tx) error) error {
	beforeTx()
	return closedAs(s.db.Update(fn))
}

// viewSealing runs fn in a read transaction, as view does, with the sealer
// set as the transaction begins, or nil if none is. A sealed value the
// transaction reads was written before it began, by a write that had a
// sealer set (updateSealing), so fn has one to open it with, unless the
// sealer was removed since.
func (s *Store) viewSealing(fn func(tx *bbolt.Tx, sl Sealer) error) error {
	return s.view(func(tx *bbolt.Tx) error { return fn(tx, s.loadSealer()) })
}

// updateSealing runs fn in a write transaction, as update does, with the
// sealer set once bbolt has given the transaction its writer lock, or nil if
// none is. A write that waited for the lock while a sealer was set seals with
// it: it never keeps a value plain after the SealInPlace that the setting set
// off, which nothing would seal.
func (s *Store) updateSealing(fn func(tx *bbolt.Tx, sl Sealer) error) error {
	return s.update(func(tx *bbolt.Tx) error { return fn(tx, s.loadSealer()) })
}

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
	err := s.viewSealing(func(tx *bbolt.Tx, sl Sealer) error {
		b, err := bucket(tx, k.Kind)
		if err != nil {
			return err
		}
		raw := b.Get([]byte(k.ID))
		if raw == nil {
			return nil
		}
		if rec, err = decode(sl, k, raw); err != nil {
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
	err := s.viewSealing(func(tx *bbolt.Tx, sl Sealer) error {
		return forEachRecordOf(tx, kind, func(k Key, raw []byte) error {
			r, err := decode(sl, k, raw)
			if err != nil {
				return err
			}
			if !r.Deleted {
				out = append(out, r)
			}
			return nil
		})
	})
	return out, err
}

// Put writes value at k with a fresh stamp from c. It is an error if the
// stored record wins, for instance because it is sticky.
func (s *Store) Put(c *hlc.Clock, k Key, value []byte, sticky bool) (Record, error) {
	return s.writeOne(c, Record{Key: k, Value: value, Sticky: sticky})
}

// Delete writes a Deleted marker at k with a fresh stamp from c.
func (s *Store) Delete(c *hlc.Clock, k Key) (Record, error) {
	return s.writeOne(c, Record{Key: k, Deleted: true})
}

// writeOne is WriteBatch of the one record r.
func (s *Store) writeOne(c *hlc.Clock, r Record) (Record, error) {
	stored, err := s.WriteBatch(c, []Record{r})
	if err != nil {
		return Record{}, err
	}
	return stored[0], nil
}

// WriteBatch writes recs, this node's own writes, in one transaction: each
// its value, or a deletion marker if it is Deleted, with a fresh stamp from
// c, in order. Every record is stored, or none is: it is an error, and
// nothing is stored, if the record at the key of one of them wins against
// it, for instance because it is sticky (ErrSuperseded). Once the
// transaction commits, it announces the records to subscribers, in order. It
// returns them as stored, with their stamps.
func (s *Store) WriteBatch(c *hlc.Clock, recs []Record) ([]Record, error) {
	stamped := make([]Record, len(recs))
	for i, r := range recs {
		r.Stamp = c.Now()
		stamped[i] = r
	}
	return s.writeStamped(stamped)
}

// Amend writes r as WriteBatch does, but stamped right after base
// (hlc.Clock.After), the stamp of the record that r was made from. So it loses
// to another change of that record, but for the rare ones that After names,
// whether the store holds it already, which is ErrSuperseded, or a peer does,
// and a merge brings it later.
func (s *Store) Amend(c *hlc.Clock, base hlc.Stamp, r Record) (Record, error) {
	r.Stamp = c.After(base)
	stored, err := s.writeStamped([]Record{r})
	if err != nil {
		return Record{}, err
	}
	return stored[0], nil
}

// writeStamped is WriteBatch of records that have their stamps.
func (s *Store) writeStamped(stamped []Record) ([]Record, error) {
	err := s.updateSealing(func(tx *bbolt.Tx, sl Sealer) error {
		for _, r := range stamped {
			won, err := putIfWins(tx, sl, r)
			if err != nil {
				return err
			}
			if !won {
				return fmt.Errorf("%w: %s/%s", ErrSuperseded, r.Key.Kind, r.Key.ID)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.announce(stamped)
	return stamped, nil
}

// Digest returns an entry for every record, markers included. It reads only
// headers, so a sealed copy of a record and a plain one have equal entries.
func (s *Store) Digest() ([]DigestEntry, error) {
	var out []DigestEntry
	err := s.scanHeaders(func(r Record) error {
		out = append(out, DigestEntry{Key: r.Key, Stamp: r.Stamp, Sticky: r.Sticky})
		return nil
	})
	return out, err
}

// Latest returns the newest stamp of any record, or the zero Stamp if empty.
func (s *Store) Latest() (hlc.Stamp, error) {
	var latest hlc.Stamp
	err := s.scanHeaders(func(r Record) error {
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
// every later write after it. When a record it removes keeps plain a value
// the sealer set seals, it sets the compaction mark in that transaction too,
// as a write that replaces one does (putIfWins).
//
// Once the transaction commits, it announces the records it stored to
// subscribers, in batch order. It announces nothing of the records it
// removed: a subscriber that keeps state from the store must load it again.
func (s *Store) Replace(c *hlc.Clock, recs []Record) error {
	if err := observeBatch(c, recs); err != nil {
		return err
	}
	var stored []Record
	err := s.updateSealing(func(tx *bbolt.Tx, sl Sealer) error {
		// A value kept plain that sl seals stays, once its bucket is
		// deleted, in a free page of the file, as one a write replaces does.
		var freesPlain bool
		err := forEachKeptPlain(tx, sl, func(Key, []byte) error {
			freesPlain = true
			return nil
		})
		if err != nil {
			return err
		}
		for _, k := range kinds {
			if err := tx.DeleteBucket([]byte(k)); err != nil {
				return fmt.Errorf("delete bucket %q: %w", k, err)
			}
			if _, err := tx.CreateBucket([]byte(k)); err != nil {
				return fmt.Errorf("create bucket %q: %w", k, err)
			}
		}
		if stored, err = putWinners(tx, sl, recs); err != nil {
			return err
		}
		if freesPlain {
			if err := setMark(tx, compactionMarkKey); err != nil {
				return err
			}
		}
		return putMergeMark(tx, c.Latest())
	})
	if err != nil {
		return err
	}
	s.announce(stored)
	return nil
}

// scanHeaders calls fn with every record, kind by kind, as its header has
// it: without its value, which it neither copies nor opens.
func (s *Store) scanHeaders(fn func(Record) error) error {
	return s.view(func(tx *bbolt.Tx) error {
		return forEachRecord(tx, func(k Key, raw []byte) error {
			r, _, err := readHeader(k, raw)
			if err != nil {
				return err
			}
			return fn(r)
		})
	})
}

// forEachRecord calls fn with the key and the stored bytes of every record,
// kind by kind. raw is bbolt's: it is valid only for the transaction.
func forEachRecord(tx *bbolt.Tx, fn func(k Key, raw []byte) error) error {
	for _, kind := range kinds {
		if err := forEachRecordOf(tx, kind, fn); err != nil {
			return err
		}
	}
	return nil
}

// forEachRecordOf calls fn with the key and the stored bytes of every record
// of kind. raw is bbolt's: it is valid only for the transaction.
func forEachRecordOf(tx *bbolt.Tx, kind Kind, fn func(k Key, raw []byte) error) error {
	b, err := bucket(tx, kind)
	if err != nil {
		return err
	}
	return b.ForEach(func(id, raw []byte) error {
		return fn(Key{Kind: kind, ID: string(id)}, raw)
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
// (4) | node (16). The header is always plain; flagSealed says the value is
// kept as a Sealer sealed it.
const (
	stampSize   = 8 + 4 + 16
	headerSize  = stampSize + 1
	flagDeleted = 1 << 0
	flagSticky  = 1 << 1
	flagSealed  = 1 << 2
	// knownFlags are the flags this version reads. A header with any other
	// bit is refused, never read as if the bit were clear.
	knownFlags = flagDeleted | flagSticky | flagSealed
)

// encode returns r as the store keeps it. Its value is sealed with sl if sl
// is set, sl seals r's key, and r is live: a deletion marker has no value.
func encode(sl Sealer, r Record) ([]byte, error) {
	var flags byte
	if r.Deleted {
		flags |= flagDeleted
	}
	if r.Sticky {
		flags |= flagSticky
	}
	value := r.Value
	if sl != nil && !r.Deleted && sl.Sealable(r.Key) {
		sealed, err := sl.Seal(r.Key, r.Value)
		if err != nil {
			return nil, fmt.Errorf("store: seal %s/%s: %w", r.Key.Kind, r.Key.ID, err)
		}
		value = sealed
		flags |= flagSealed
	}
	buf := make([]byte, headerSize, headerSize+len(value))
	putStamp(buf, r.Stamp)
	buf[stampSize] = flags
	return append(buf, value...), nil
}

// readHeader returns what raw's header says of the record at k: the record
// without its value, and whether that value is sealed. Merging and comparing
// stores need no more, so they need no sealer.
func readHeader(k Key, raw []byte) (r Record, sealed bool, err error) {
	if len(raw) < headerSize {
		return Record{}, false, fmt.Errorf("store: record %s/%s is %d bytes, shorter than the %d byte header", k.Kind, k.ID, len(raw), headerSize)
	}
	flags := raw[stampSize]
	if flags&^knownFlags != 0 {
		return Record{}, false, fmt.Errorf("store: record %s/%s has flags %08b, with bits this version does not know", k.Kind, k.ID, flags)
	}
	r = Record{
		Key:     k,
		Stamp:   readStamp(raw),
		Deleted: flags&flagDeleted != 0,
		Sticky:  flags&flagSticky != 0,
	}
	return r, flags&flagSealed != 0, nil
}

// decode returns the record at k that raw holds, its value opened with sl if
// the header says it is sealed: with no sealer set, that is ErrNoSealer.
// Whether a value is sealed is the header's to say, not sl's, so a value kept
// plain before a sealer was set still reads. decode copies out of raw, which
// bbolt only keeps valid for the transaction.
func decode(sl Sealer, k Key, raw []byte) (Record, error) {
	r, sealed, err := readHeader(k, raw)
	if err != nil {
		return Record{}, err
	}
	value := raw[headerSize:]
	if sealed {
		if sl == nil {
			return Record{}, fmt.Errorf("%w: %s/%s", ErrNoSealer, k.Kind, k.ID)
		}
		if value, err = sl.Open(k, value); err != nil {
			return Record{}, fmt.Errorf("store: open %s/%s: %w", k.Kind, k.ID, err)
		}
	}
	if len(value) > 0 {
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
