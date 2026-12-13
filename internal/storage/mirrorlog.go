package storage

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// The log of a Synced folder's changing calls, which its owner keeps in
// synced-log in its data directory (nodefiles.SyncedLog), and sends from to
// each other node of the container's list (mirrorSender).
//
// The log is one file, mirrorOpsFile. Its header is the sequence of the
// first call it keeps and that call's offset, each eight bytes, big-endian;
// each call follows as its four-byte big-endian length and the MirrorOp. A
// trim moves the header past the calls every node has; once the bytes
// trimmed are more than mirrorCompactBytes and than those kept, the calls
// kept are written to a new file, synced, which is renamed over the old:
// the header always matches its file, so a crash at most brings trimmed
// calls back. An append is written, not synced: the owner syncs the log at
// each FSYNC and FSYNCDIR (mirrorLog.sync). A crash can tear what was
// appended since, which opening cuts away (mirrorLog.cut).

const (
	mirrorOpsFile = "ops"
	// maxMirrorLogBytes is the most bytes of calls a log keeps: an append
	// past it drops the oldest, which a node that hasn't applied them then
	// can't get from the log (errTrimmed).
	maxMirrorLogBytes = 64 << 20
	// mirrorCompactBytes is how many bytes a trim leaves dead in the file
	// before it is compacted, if they are also more than the bytes kept.
	mirrorCompactBytes = 4 << 20
	// mirrorBatchBytes is about how many bytes of calls from returns: at
	// least one call, and no more than fit, past the first.
	mirrorBatchBytes  = 1 << 20
	mirrorHeaderBytes = 16
	// maxMirrorRecordBytes bounds one call as the log reads it back: a
	// WRITE carries at most maxRead bytes, as the kernel sends.
	maxMirrorRecordBytes = 4 << 20
)

// errTrimmed is the error of from for a call the log no longer keeps.
var errTrimmed = errors.New("storage: the mirror log no longer keeps that call")

// mirrorLog is the log of one Synced folder's changing calls, in sequence,
// from 1. It is safe for concurrent use.
type mirrorLog struct {
	dir string
	// cut is how many bytes opening cut from the end of the file: what a
	// crash tore of the calls appended after the last sync.
	cut int64
	// lastSeq is the sequence of the last call logged, which only an
	// append changes: read without l.mu, which a sync or a compaction
	// holds for as long as the disk takes.
	lastSeq atomic.Uint64

	mu      sync.Mutex
	file    *os.File
	base    uint64  // the sequence of the first call kept
	offsets []int64 // of each call kept, from base
	end     int64   // the end of the last call, where the next goes
}

// openMirrorLog opens the log in dir, made 0700 if it isn't there, with no
// call if it has no file yet. A torn call at the end of the file, and any
// after it, is cut away (cut).
func openMirrorLog(dir string) (*mirrorLog, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}
	path := filepath.Join(dir, mirrorOpsFile)
	if err := os.Remove(path + ".new"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("storage: %w", err)
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		file, err = writeLogFile(dir, 1, nil, 0)
	}
	if err != nil {
		return nil, fmt.Errorf("storage: open the mirror log in %s: %w", dir, err)
	}
	l := &mirrorLog{dir: dir, file: file}
	if err := l.load(); err != nil {
		return nil, errors.Join(fmt.Errorf("storage: the mirror log in %s: %w", dir, err), file.Close())
	}
	return l, nil
}

// load reads the header and the offset of each call, and cuts what follows
// the last whole call that is next in sequence.
func (l *mirrorLog) load() error {
	info, err := l.file.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	header := make([]byte, mirrorHeaderBytes)
	if _, err := l.file.ReadAt(header, 0); err != nil {
		return fmt.Errorf("its header: %w", err)
	}
	l.base = binary.BigEndian.Uint64(header)
	first := int64(binary.BigEndian.Uint64(header[8:]))
	if l.base == 0 || first < mirrorHeaderBytes || first > size {
		return fmt.Errorf("its header gives call %d at offset %d, in a file of %d bytes", l.base, first, size)
	}
	r := bufio.NewReader(io.NewSectionReader(l.file, first, size-first))
	at := first
	for {
		n, ok := nextRecord(r, l.base+uint64(len(l.offsets)))
		if !ok {
			break
		}
		l.offsets = append(l.offsets, at)
		at += n
	}
	l.end = at
	l.lastSeq.Store(l.lastLocked())
	if at < size {
		l.cut = size - at
		if err := l.file.Truncate(at); err != nil {
			return err
		}
	}
	return nil
}

// nextRecord reads the next call of r, and returns its length in the file,
// with ok false if there is none whole, or it isn't the call at seq.
func nextRecord(r *bufio.Reader, seq uint64) (n int64, ok bool) {
	var length [4]byte
	if _, err := io.ReadFull(r, length[:]); err != nil {
		return 0, false
	}
	size := binary.BigEndian.Uint32(length[:])
	if size > maxMirrorRecordBytes {
		return 0, false
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(r, b); err != nil {
		return 0, false
	}
	op := &pb.MirrorOp{}
	if err := proto.Unmarshal(b, op); err != nil || op.GetSeq() != seq {
		return 0, false
	}
	return int64(len(length)) + int64(size), true
}

// writeLogFile writes the log file in dir anew, synced: the calls from
// base, which are the first live bytes of from. It is written under another
// name, then renamed. It returns the file, open.
func writeLogFile(dir string, base uint64, from io.ReaderAt, live int64) (*os.File, error) {
	path := filepath.Join(dir, mirrorOpsFile)
	file, err := os.OpenFile(path+".new", os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	header := make([]byte, mirrorHeaderBytes)
	binary.BigEndian.PutUint64(header, base)
	binary.BigEndian.PutUint64(header[8:], mirrorHeaderBytes)
	_, err = file.Write(header)
	if err == nil && live > 0 {
		_, err = io.Copy(file, io.NewSectionReader(from, 0, live))
	}
	if err == nil {
		err = file.Sync()
	}
	if err == nil {
		err = os.Rename(path+".new", path)
	}
	if err == nil {
		err = syncDir(dir)
	}
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

// syncDir returns once the names in dir are on the disk.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// last returns the sequence of the last call logged: 0 for none ever.
func (l *mirrorLog) last() uint64 { return l.lastSeq.Load() }

func (l *mirrorLog) lastLocked() uint64 { return l.base - 1 + uint64(len(l.offsets)) }

// first returns the offset of the first call kept, or the end if none is.
// l.mu is held.
func (l *mirrorLog) first() int64 {
	if len(l.offsets) == 0 {
		return l.end
	}
	return l.offsets[0]
}

// append logs op, which must be the call after the last. Past
// maxMirrorLogBytes, the oldest calls are dropped first.
func (l *mirrorLog) append(op *pb.MirrorOp) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if op.GetSeq() != l.lastLocked()+1 {
		return fmt.Errorf("storage: call %d appended to a mirror log whose last is %d", op.GetSeq(), l.lastLocked())
	}
	b, err := proto.Marshal(op)
	if err != nil {
		return fmt.Errorf("storage: encode call %d: %w", op.GetSeq(), err)
	}
	if len(b) > maxMirrorRecordBytes {
		return fmt.Errorf("storage: call %d is %d bytes, more than a mirror log keeps", op.GetSeq(), len(b))
	}
	record := binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(b)), uint32(len(b)))
	record = append(record, b...)
	drop := 0
	for drop < len(l.offsets) && l.end-l.offsets[drop]+int64(len(record)) > maxMirrorLogBytes {
		drop++
	}
	if drop > 0 {
		if err := l.dropLocked(drop); err != nil {
			return err
		}
	}
	if _, err := l.file.WriteAt(record, l.end); err != nil {
		return fmt.Errorf("storage: append call %d to the mirror log in %s: %w", op.GetSeq(), l.dir, err)
	}
	l.offsets = append(l.offsets, l.end)
	l.end += int64(len(record))
	l.lastSeq.Store(op.GetSeq())
	return nil
}

// trim drops the calls up to upTo, which every node has applied.
func (l *mirrorLog) trim(upTo uint64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if upTo > l.lastLocked() {
		return fmt.Errorf("storage: the mirror log trimmed to %d, past its last call, %d", upTo, l.lastLocked())
	}
	if upTo < l.base {
		return nil
	}
	return l.dropLocked(int(upTo - l.base + 1))
}

// dropLocked drops the oldest n calls kept, and compacts the file once
// enough of it is dead. l.mu is held.
func (l *mirrorLog) dropLocked(n int) error {
	l.offsets = l.offsets[n:]
	l.base += uint64(n)
	first := l.first()
	dead, live := first-mirrorHeaderBytes, l.end-first
	if dead < mirrorCompactBytes || dead < live {
		header := make([]byte, mirrorHeaderBytes)
		binary.BigEndian.PutUint64(header, l.base)
		binary.BigEndian.PutUint64(header[8:], uint64(first))
		if _, err := l.file.WriteAt(header, 0); err != nil {
			return fmt.Errorf("storage: trim the mirror log in %s: %w", l.dir, err)
		}
		return nil
	}
	file, err := writeLogFile(l.dir, l.base, io.NewSectionReader(l.file, first, live), live)
	if err != nil {
		return fmt.Errorf("storage: compact the mirror log in %s: %w", l.dir, err)
	}
	old := l.file
	l.file = file
	for i := range l.offsets {
		l.offsets[i] -= dead
	}
	l.end -= dead
	if err := old.Close(); err != nil {
		return fmt.Errorf("storage: close the mirror log's old file in %s: %w", l.dir, err)
	}
	return nil
}

// from returns the calls from seq on, about mirrorBatchBytes of them: at
// least one, unless seq is past the last, when there are none. A seq the
// log no longer keeps is errTrimmed; one beyond the next is an error.
func (l *mirrorLog) from(seq uint64) ([]*pb.MirrorOp, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	last := l.lastLocked()
	switch {
	case seq < l.base:
		return nil, fmt.Errorf("%w: call %d, before the first kept, %d", errTrimmed, seq, l.base)
	case seq > last+1:
		return nil, fmt.Errorf("storage: call %d asked of a mirror log whose last is %d", seq, last)
	case seq == last+1:
		return nil, nil
	}
	i := int(seq - l.base)
	endOf := func(k int) int64 {
		if k+1 < len(l.offsets) {
			return l.offsets[k+1]
		}
		return l.end
	}
	start, j := l.offsets[i], i+1
	for j < len(l.offsets) && endOf(j)-start <= mirrorBatchBytes {
		j++
	}
	buf := make([]byte, endOf(j-1)-start)
	if _, err := l.file.ReadAt(buf, start); err != nil {
		return nil, fmt.Errorf("storage: read the mirror log in %s: %w", l.dir, err)
	}
	ops := make([]*pb.MirrorOp, 0, j-i)
	for len(buf) > 0 {
		size := binary.BigEndian.Uint32(buf)
		op := &pb.MirrorOp{}
		if err := proto.Unmarshal(buf[4:4+size], op); err != nil {
			return nil, fmt.Errorf("storage: the mirror log in %s: call %d: %w", l.dir, seq+uint64(len(ops)), err)
		}
		ops = append(ops, op)
		buf = buf[4+size:]
	}
	return ops, nil
}

// sync returns once every call appended is on the disk.
func (l *mirrorLog) sync() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.file.Sync(); err != nil {
		return fmt.Errorf("storage: sync the mirror log in %s: %w", l.dir, err)
	}
	return nil
}

func (l *mirrorLog) close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.file.Close()
}

// loggedCall returns req as a Synced folder's log keeps it, once the
// owner's copy answered resp, or nil if it keeps nothing of it: a read, a
// call that failed, an OPEN that neither writes nor truncates, or a RELEASE
// of a handle whose OPEN or CREATE wasn't logged (logged says whether it
// was). An OPEN or CREATE carries the handle it answered; a WRITE, the part
// of its data written, failed or not; a RELEASE is kept even if it failed,
// as the handle is gone all the same.
func loggedCall(req *pb.FileCallRequest, resp *pb.FileCallResponse, logged func(fh uint64) bool) *pb.FileCallRequest {
	switch req.GetOp() {
	case pb.FileOp_FILE_OP_WRITE:
		if resp.GetWritten() == 0 {
			return nil
		}
		c := proto.CloneOf(req)
		c.Data = c.Data[:resp.GetWritten()]
		return c
	case pb.FileOp_FILE_OP_RELEASE:
		if !logged(req.GetHandle()) {
			return nil
		}
		return req
	}
	if resp.GetErrno() != 0 {
		return nil
	}
	switch req.GetOp() {
	case pb.FileOp_FILE_OP_OPEN:
		if !req.GetFlags().GetWrite() && !req.GetFlags().GetTruncate() {
			return nil
		}
		fallthrough
	case pb.FileOp_FILE_OP_CREATE:
		c := proto.CloneOf(req)
		c.Handle = resp.GetHandle()
		return c
	case pb.FileOp_FILE_OP_SETATTR, pb.FileOp_FILE_OP_FSYNC, pb.FileOp_FILE_OP_FSYNCDIR, pb.FileOp_FILE_OP_MKDIR,
		pb.FileOp_FILE_OP_REMOVE, pb.FileOp_FILE_OP_RENAME, pb.FileOp_FILE_OP_LINK, pb.FileOp_FILE_OP_SYMLINK:
		return req
	}
	return nil
}
