package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

// The position of this node's copy of a Cluster folder, whether this node
// owns the folder or keeps a copy of another node's: whose calls the copy
// holds, and how far it has come. It is in a file of its own in the folder's
// log folder (nodefiles.ClusterLog), copyPositionFile, which whatever has the
// copy open holds locked: the copy in charge while this node owns the
// folder (openMirroredFolder), the MirrorServer while it keeps another
// node's (openCopy). Each save is synced.
//
// A copy is clean while it is as its position says, on its disk. It is dirty
// from before its first change after a sync until the next sync of its file
// system: a process that stops in between, by a crash or a power cut, leaves
// it dirty, and the changes since its last sync may be on the disk in part.
// The next to open it takes it as differing from any owner's: a copy kept for
// another node then waits for a catch-up; the owner begins a new log.
//
// A copy is partial from before the first change a comparison makes to it,
// as it catches up or as a new owner takes over, until the comparison is
// done (catchUp): its files may then be of several moments, and it is
// trusted as no one's, through any restart. It is never served to compare
// with, nor started on, and placement passes over it.

const (
	copyPositionFile  = "applied"
	copyPositionBytes = 16 + 8 + 16 + 8 + 8 + 1
)

// copyState is whether a copy is as its position says.
type copyState byte

const (
	copyClean   copyState = iota // as its position says, on its disk
	copyDirty                    // it may hold changes past its position
	copyDiffers                  // it differs from any owner's: it waits for a catch-up
	copyPartial                  // a comparison has changed it in part: it is no one's until it is done
)

// differs reports whether a copy in state s differs from any owner's.
func (s copyState) differs() bool { return s == copyDiffers || s == copyPartial }

// copyPosition is whose calls a copy holds, and how far it has come.
type copyPosition struct {
	owner      uuid.UUID // the node whose calls the copy holds: uuid.Nil for none
	generation uint64    // of those calls
	log        uuid.UUID // the ID of the owner's log they are of
	logNumber  uint64    // that log's number (mirrorLog)
	seq        uint64    // the sequence of the last applied
	state      copyState
}

// held reports whether the copy holds the calls of an owner's log.
func (p copyPosition) held() bool { return p.owner != uuid.Nil }

func encodePosition(p copyPosition) []byte {
	b := make([]byte, 0, copyPositionBytes)
	b = append(b, p.owner[:]...)
	b = binary.BigEndian.AppendUint64(b, p.generation)
	b = append(b, p.log[:]...)
	b = binary.BigEndian.AppendUint64(b, p.logNumber)
	b = binary.BigEndian.AppendUint64(b, p.seq)
	return append(b, byte(p.state))
}

func decodePosition(b []byte) (copyPosition, error) {
	if len(b) != copyPositionBytes {
		return copyPosition{}, fmt.Errorf("it is %d bytes, not %d", len(b), copyPositionBytes)
	}
	p := copyPosition{
		generation: binary.BigEndian.Uint64(b[16:]),
		logNumber:  binary.BigEndian.Uint64(b[40:]),
		seq:        binary.BigEndian.Uint64(b[48:]),
		state:      copyState(b[56]),
	}
	copy(p.owner[:], b[:16])
	copy(p.log[:], b[24:40])
	if p.state > copyPartial {
		return copyPosition{}, fmt.Errorf("its state is %d", p.state)
	}
	return p, nil
}

// errCopyInUse is the error of openPositionFile for a copy open elsewhere,
// in this process or another.
var errCopyInUse = errors.New("storage: the copy is in use on this node")

// positionFile is a copy's position file, open, and locked.
type positionFile struct{ f *os.File }

// openPositionFile opens the position file in dir, made 0700 if it isn't
// there, and locks it, and returns the copy's position: none for a file just
// made. One held elsewhere, in this process or another, is errCopyInUse.
func openPositionFile(dir string) (*positionFile, copyPosition, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, copyPosition{}, err
	}
	f, err := os.OpenFile(filepath.Join(dir, copyPositionFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, copyPosition{}, err
	}
	err = lockPositionFile(f, unix.LOCK_EX)
	var pos copyPosition
	if err == nil {
		pos, err = readLockedPosition(f, dir)
	}
	if err != nil {
		return nil, copyPosition{}, errors.Join(err, f.Close())
	}
	return &positionFile{f: f}, pos, nil
}

// readPosition returns the position in the position file in dir, of a copy
// not open here (withPosition).
func readPosition(dir string) (copyPosition, error) {
	var pos copyPosition
	err := withPosition(dir, func(p copyPosition) error {
		pos = p
		return nil
	})
	return pos, err
}

// withPosition calls read with the position in the position file in dir,
// of a copy not open here: none if there is no file. It holds the file's
// lock, shared, until read returns, so it never reads a save half made, and
// the copy isn't opened meanwhile. One open, by this process or another, is
// errCopyInUse.
func withPosition(dir string, read func(copyPosition) error) error {
	f, err := os.Open(filepath.Join(dir, copyPositionFile))
	if errors.Is(err, os.ErrNotExist) {
		return read(copyPosition{})
	}
	if err != nil {
		return err
	}
	err = lockPositionFile(f, unix.LOCK_SH)
	var pos copyPosition
	if err == nil {
		pos, err = readLockedPosition(f, dir)
	}
	if err == nil {
		err = read(pos)
	}
	return errors.Join(err, f.Close())
}

// lockPositionFile takes the lock of f, a position file, as how says,
// without waiting: one held through another open file, in this process or
// another, is errCopyInUse.
func lockPositionFile(f *os.File, how int) error {
	err := unix.Flock(int(f.Fd()), how|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return errCopyInUse
	}
	return err
}

// readLockedPosition reads the position in f, the position file in dir,
// locked: none if it is empty.
func readLockedPosition(f *os.File, dir string) (copyPosition, error) {
	b, err := io.ReadAll(f)
	if err != nil || len(b) == 0 {
		return copyPosition{}, err
	}
	pos, err := decodePosition(b)
	if err != nil {
		return copyPosition{}, fmt.Errorf("the copy's position in %s: %w", dir, err)
	}
	return pos, nil
}

// save saves pos, synced.
func (pf *positionFile) save(pos copyPosition) error {
	if _, err := pf.f.WriteAt(encodePosition(pos), 0); err != nil {
		return fmt.Errorf("save the copy's position: %w", err)
	}
	if err := pf.f.Sync(); err != nil {
		return fmt.Errorf("sync the copy's position: %w", err)
	}
	return nil
}

// close closes the file, which lets go of its lock.
func (pf *positionFile) close() error { return pf.f.Close() }

// folderEmpty reports whether the folder f serves holds nothing.
func folderEmpty(f *folder) (bool, error) {
	d, err := f.root.Open(".")
	if err != nil {
		return false, err
	}
	_, err = d.Readdirnames(1)
	closeErr := d.Close()
	switch {
	case errors.Is(err, io.EOF):
		return true, closeErr
	case err != nil:
		return false, errors.Join(err, closeErr)
	}
	return false, closeErr
}

// syncFolder returns once the file system that holds the folder f serves is
// on its disk: a copy's position needs the whole copy, every file of it.
func syncFolder(f *folder) error {
	root, err := f.root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(syncFileSystem(root), root.Close())
}
