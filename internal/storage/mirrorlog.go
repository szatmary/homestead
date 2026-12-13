package storage

import (
	"bufio"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// The log of a Synced folder's changing calls, which its owner keeps in
// synced-log in its data directory (nodefiles.SyncedLog), and sends from to
// each other node of the container's list (mirrorSender).
//
// A log has an ID, which a copy knows its calls by, and a number, which
// orders the logs of one owner and generation: 1 for the owner's first of
// the generation, and one more for each it begins after (openMirroredFolder).
// A sequence counts the calls of one log, and a new log's begins again at 1,
// so copies order by (generation, log number, sequence). The log's file,
// mirrorLogFile, holds the 16 bytes of the ID, the number, as eight bytes
// big-endian, and a byte, 1 if the log began on an empty copy. Its calls
// are in a run of segment files, each named by the sequence of its first call
// (segmentName), in which each call follows as its four-byte big-endian
// length and the MirrorOp. Calls are appended to the last segment until it
// holds mirrorSegmentBytes; the next call then starts a segment of its own.
// A trim, and the cap, remove whole segments, the oldest first, and never the
// last: an append never copies the log. An append is written, not synced:
// the owner continues a log only after a clean close, which syncs it
// (openMirroredFolder), and begins a new one otherwise.

const (
	mirrorLogFile       = "log"
	mirrorLogFileBytes  = 16 + 8 + 1
	mirrorSegmentPrefix = "ops-"
	// maxMirrorLogBytes is the most bytes of calls a log keeps: an append
	// past it removes the oldest segments, whose calls a node that hasn't
	// applied them then can't get from the log (errTrimmed).
	maxMirrorLogBytes = 64 << 20
	// mirrorSegmentBytes is how many bytes of calls a segment holds before
	// the next call starts a segment of its own.
	mirrorSegmentBytes = 8 << 20
	// mirrorBatchBytes is about how many bytes of calls from returns: at
	// least one, and no more than fit, past the first.
	mirrorBatchBytes = 1 << 20
	// maxMirrorRecordBytes bounds one call as the log reads it back: a
	// WRITE carries at most maxRead bytes, as the kernel sends.
	maxMirrorRecordBytes = 4 << 20
)

// errTrimmed is the error of from for a call the log no longer keeps.
var errTrimmed = errors.New("storage: the mirror log no longer keeps that call")

// mirrorLog is the log of one Synced folder's changing calls, in sequence,
// from 1. It is safe for concurrent use.
type mirrorLog struct {
	dir       string
	id        uuid.UUID // the log's: a copy that holds another log's calls differs from its owner's
	number    uint64    // the log's, among its owner's of the generation, from 1
	fromEmpty bool      // the log began on an empty copy
	// lastSeq is the sequence of the last call logged, which only an
	// append changes: read without l.mu, which a sync or a read holds for
	// as long as the disk takes.
	lastSeq atomic.Uint64

	mu       sync.Mutex
	segments []*logSegment // in order of sequence, never none: calls are appended to the last
	bytes    int64         // of calls, in every segment
}

// logSegment is one file of a log.
type logSegment struct {
	first   uint64 // the sequence of its first call, which names it
	file    *os.File
	offsets []int64 // of each call in it
	size    int64   // where the next call goes
}

// segmentName is the name of the segment whose first call is at seq.
func segmentName(seq uint64) string { return fmt.Sprintf("%s%020d", mirrorSegmentPrefix, seq) }

// last is the sequence of the segment's last call: first-1 for none.
func (s *logSegment) last() uint64 { return s.first + uint64(len(s.offsets)) - 1 }

// end is where the segment's call i ends.
func (s *logSegment) end(i int) int64 {
	if i+1 < len(s.offsets) {
		return s.offsets[i+1]
	}
	return s.size
}

// newMirrorLog begins a new log in dir, made 0700 if it isn't there, with a
// new ID, the number number, and no call: any log there is removed.
// fromEmpty says whether it begins on an empty copy.
func newMirrorLog(dir string, number uint64, fromEmpty bool) (*mirrorLog, error) {
	l := &mirrorLog{dir: dir, id: uuid.New(), number: number, fromEmpty: fromEmpty}
	if err := l.begin(); err != nil {
		return nil, errors.Join(fmt.Errorf("storage: begin a mirror log in %s: %w", dir, err), l.close())
	}
	return l, nil
}

// removeMirrorLog removes the log in dir, if any: its file and segments.
func removeMirrorLog(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == mirrorLogFile || strings.HasPrefix(e.Name(), mirrorSegmentPrefix) {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// begin removes the log in l.dir, if any, and writes l's file, synced, and
// its first segment.
func (l *mirrorLog) begin() error {
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		return err
	}
	if err := removeMirrorLog(l.dir); err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(l.dir, mirrorLogFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	var fromEmpty byte
	if l.fromEmpty {
		fromEmpty = 1
	}
	b := make([]byte, 0, mirrorLogFileBytes)
	b = append(b, l.id[:]...)
	b = binary.BigEndian.AppendUint64(b, l.number)
	_, err = file.Write(append(b, fromEmpty))
	if err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	return l.addSegment(1)
}

// openMirrorLog opens the log in dir. A log that doesn't read whole, each
// call next in sequence, is an error.
func openMirrorLog(dir string) (*mirrorLog, error) {
	l := &mirrorLog{dir: dir}
	if err := l.load(); err != nil {
		return nil, errors.Join(fmt.Errorf("storage: the mirror log in %s: %w", dir, err), l.close())
	}
	l.lastSeq.Store(l.lastLocked())
	return l, nil
}

// load reads the log's file, opens each segment, in order, and reads the
// offset of each call.
func (l *mirrorLog) load() error {
	b, err := os.ReadFile(filepath.Join(l.dir, mirrorLogFile))
	if err != nil {
		return err
	}
	if len(b) != mirrorLogFileBytes || binary.BigEndian.Uint64(b[16:]) == 0 || b[24] > 1 {
		return fmt.Errorf("its file %s holds %x", mirrorLogFile, b)
	}
	l.id, l.number, l.fromEmpty = uuid.UUID(b[:16]), binary.BigEndian.Uint64(b[16:]), b[24] == 1
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return err
	}
	var firsts []uint64
	for _, e := range entries {
		digits, ok := strings.CutPrefix(e.Name(), mirrorSegmentPrefix)
		if !ok {
			continue
		}
		first, err := strconv.ParseUint(digits, 10, 64)
		if err != nil || first == 0 || segmentName(first) != e.Name() {
			return fmt.Errorf("the file %s is no segment", e.Name())
		}
		firsts = append(firsts, first)
	}
	if len(firsts) == 0 {
		return errors.New("it has no segment")
	}
	slices.Sort(firsts)
	for _, first := range firsts {
		if n := len(l.segments); n > 0 && l.segments[n-1].last()+1 != first {
			return fmt.Errorf("segment %d follows call %d", first, l.segments[n-1].last())
		}
		file, err := os.OpenFile(filepath.Join(l.dir, segmentName(first)), os.O_RDWR, 0)
		if err != nil {
			return err
		}
		s := &logSegment{first: first, file: file}
		l.segments = append(l.segments, s)
		if err := s.load(); err != nil {
			return fmt.Errorf("segment %d: %w", first, err)
		}
		l.bytes += s.size
	}
	return nil
}

// load reads the offset of each call in the segment, which must hold whole
// calls, each next in sequence.
func (s *logSegment) load() error {
	info, err := s.file.Stat()
	if err != nil {
		return err
	}
	r := bufio.NewReader(io.NewSectionReader(s.file, 0, info.Size()))
	for s.size < info.Size() {
		n, err := nextRecord(r, s.last()+1)
		if err != nil {
			return fmt.Errorf("at offset %d: %w", s.size, err)
		}
		s.offsets = append(s.offsets, s.size)
		s.size += n
	}
	return nil
}

// nextRecord reads the next call of r, which must be the call at seq, and
// returns its length in the file.
func nextRecord(r *bufio.Reader, seq uint64) (int64, error) {
	var length [4]byte
	if _, err := io.ReadFull(r, length[:]); err != nil {
		return 0, fmt.Errorf("call %d's length: %w", seq, err)
	}
	size := binary.BigEndian.Uint32(length[:])
	if size > maxMirrorRecordBytes {
		return 0, fmt.Errorf("call %d is %d bytes, more than a call can be", seq, size)
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(r, b); err != nil {
		return 0, fmt.Errorf("call %d: %w", seq, err)
	}
	op := &pb.MirrorOp{}
	if err := proto.Unmarshal(b, op); err != nil {
		return 0, fmt.Errorf("call %d: %w", seq, err)
	}
	if op.GetSeq() != seq {
		return 0, fmt.Errorf("call %d where call %d goes", op.GetSeq(), seq)
	}
	return int64(len(length)) + int64(size), nil
}

// addSegment makes the segment whose first call is at seq, and appends to
// it from now on. l.mu is held, or l isn't shared yet.
func (l *mirrorLog) addSegment(seq uint64) error {
	file, err := os.OpenFile(filepath.Join(l.dir, segmentName(seq)), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	l.segments = append(l.segments, &logSegment{first: seq, file: file})
	return nil
}

// removeFirst removes the oldest segment. l.mu is held.
func (l *mirrorLog) removeFirst() error {
	s := l.segments[0]
	l.segments = l.segments[1:]
	l.bytes -= s.size
	if err := errors.Join(s.file.Close(), os.Remove(s.file.Name())); err != nil {
		return fmt.Errorf("storage: remove a segment of the mirror log in %s: %w", l.dir, err)
	}
	return nil
}

// first returns the sequence of the first call the log keeps, or of the
// next call if it keeps none.
func (l *mirrorLog) first() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.segments[0].first
}

// last returns the sequence of the last call logged: 0 for none ever.
func (l *mirrorLog) last() uint64 { return l.lastSeq.Load() }

func (l *mirrorLog) lastLocked() uint64 { return l.segments[len(l.segments)-1].last() }

// append logs op, which must be the call after the last. Past
// maxMirrorLogBytes, the oldest segments are removed first.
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
	if l.segments[len(l.segments)-1].size >= mirrorSegmentBytes {
		if err := l.addSegment(op.GetSeq()); err != nil {
			return fmt.Errorf("storage: start a segment of the mirror log in %s: %w", l.dir, err)
		}
	}
	for len(l.segments) > 1 && l.bytes+int64(len(record)) > maxMirrorLogBytes {
		if err := l.removeFirst(); err != nil {
			return err
		}
	}
	s := l.segments[len(l.segments)-1]
	if _, err := s.file.WriteAt(record, s.size); err != nil {
		return fmt.Errorf("storage: append call %d to the mirror log in %s: %w", op.GetSeq(), l.dir, err)
	}
	s.offsets = append(s.offsets, s.size)
	s.size += int64(len(record))
	l.bytes += int64(len(record))
	l.lastSeq.Store(op.GetSeq())
	return nil
}

// trim removes each segment, but the last, whose calls are all at or below
// upTo, which every node has applied.
func (l *mirrorLog) trim(upTo uint64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if upTo > l.lastLocked() {
		return fmt.Errorf("storage: the mirror log trimmed to %d, past its last call, %d", upTo, l.lastLocked())
	}
	for len(l.segments) > 1 && l.segments[0].last() <= upTo {
		if err := l.removeFirst(); err != nil {
			return err
		}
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
	switch first := l.segments[0].first; {
	case seq < first:
		return nil, fmt.Errorf("%w: call %d, before the first kept, %d", errTrimmed, seq, first)
	case seq > last+1:
		return nil, fmt.Errorf("storage: call %d asked of a mirror log whose last is %d", seq, last)
	case seq == last+1:
		return nil, nil
	}
	k, _ := slices.BinarySearchFunc(l.segments, seq, func(s *logSegment, seq uint64) int { return cmp.Compare(s.first, seq+1) })
	var ops []*pb.MirrorOp
	var bytes int64
	for _, s := range l.segments[k-1:] {
		i := int(seq + uint64(len(ops)) - s.first)
		j := i
		for j < len(s.offsets) && (len(ops) == 0 && j == i || bytes+s.end(j)-s.offsets[i] <= mirrorBatchBytes) {
			j++
		}
		if j == i {
			break
		}
		read, err := s.read(i, j)
		if err != nil {
			return nil, fmt.Errorf("storage: read the mirror log in %s: %w", l.dir, err)
		}
		ops = append(ops, read...)
		bytes += s.end(j-1) - s.offsets[i]
		if j < len(s.offsets) {
			break
		}
	}
	return ops, nil
}

// read returns the segment's calls i up to j.
func (s *logSegment) read(i, j int) ([]*pb.MirrorOp, error) {
	buf := make([]byte, s.end(j-1)-s.offsets[i])
	if _, err := s.file.ReadAt(buf, s.offsets[i]); err != nil {
		return nil, err
	}
	ops := make([]*pb.MirrorOp, 0, j-i)
	for len(buf) > 0 {
		size := binary.BigEndian.Uint32(buf)
		op := &pb.MirrorOp{}
		if err := proto.Unmarshal(buf[4:4+size], op); err != nil {
			return nil, fmt.Errorf("call %d: %w", s.first+uint64(i+len(ops)), err)
		}
		ops = append(ops, op)
		buf = buf[4+size:]
	}
	return ops, nil
}

// sync returns once every call appended, and every segment made or
// removed, is on the disk: the log is whole as of its last call.
func (l *mirrorLog) sync() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.segments {
		if err := s.file.Sync(); err != nil {
			return fmt.Errorf("storage: sync the mirror log in %s: %w", l.dir, err)
		}
	}
	if err := syncDir(l.dir); err != nil {
		return fmt.Errorf("storage: sync the mirror log in %s: %w", l.dir, err)
	}
	return nil
}

// syncDir returns once the names in dir are on the disk.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func (l *mirrorLog) close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	var errs []error
	for _, s := range l.segments {
		errs = append(errs, s.file.Close())
	}
	return errors.Join(errs...)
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
