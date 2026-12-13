package storage

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// writeOp is a logged WRITE of data, at seq.
func writeOp(seq uint64, data []byte) *pb.MirrorOp {
	return &pb.MirrorOp{Generation: 1, Seq: seq, Call: &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: 7, Offset: int64(seq), Data: data}}
}

// newTestLog begins a log in dir, closed as the test ends.
func newTestLog(t *testing.T, dir string) *mirrorLog {
	t.Helper()
	l, err := newMirrorLog(dir, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.close() })
	return l
}

// reopenTestLog opens the log in dir, closed as the test ends.
func reopenTestLog(t *testing.T, dir string) *mirrorLog {
	t.Helper()
	l, err := openMirrorLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.close() })
	return l
}

// wantSeqs fails the test unless ops are the ops at seqs, in order.
func wantSeqs(t *testing.T, ops []*pb.MirrorOp, first, last uint64) {
	t.Helper()
	if uint64(len(ops)) != last-first+1 {
		t.Fatalf("got %d ops, want %d to %d", len(ops), first, last)
	}
	for i, op := range ops {
		if op.GetSeq() != first+uint64(i) {
			t.Fatalf("op %d has seq %d, want %d", i, op.GetSeq(), first+uint64(i))
		}
	}
}

// appendAll appends the ops from seq to last, each a WRITE of size bytes.
func appendAll(t *testing.T, l *mirrorLog, first, last uint64, size int) {
	t.Helper()
	data := make([]byte, size)
	for seq := first; seq <= last; seq++ {
		if err := l.append(writeOp(seq, data)); err != nil {
			t.Fatal(err)
		}
	}
}

// segmentsIn returns the names of the log's segments in dir, and how many
// bytes they hold.
func segmentsIn(t *testing.T, dir string) (names []string, size int64) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), mirrorSegmentPrefix) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, e.Name())
		size += info.Size()
	}
	return names, size
}

func TestMirrorLogAppendsAndReadsFrom(t *testing.T) {
	l := newTestLog(t, t.TempDir())
	if l.last() != 0 {
		t.Fatalf("a new log's last = %d, want 0", l.last())
	}
	for seq := uint64(1); seq <= 5; seq++ {
		if err := l.append(writeOp(seq, []byte{byte(seq)})); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.append(writeOp(7, nil)); err == nil {
		t.Fatal("appending seq 7 after 5 succeeded")
	}
	if l.last() != 5 {
		t.Fatalf("last = %d, want 5", l.last())
	}
	ops, err := l.from(3)
	if err != nil {
		t.Fatal(err)
	}
	wantSeqs(t, ops, 3, 5)
	if !bytes.Equal(ops[0].GetCall().GetData(), []byte{3}) {
		t.Fatalf("op 3 carries %v", ops[0].GetCall().GetData())
	}
	if ops, err := l.from(6); err != nil || len(ops) != 0 {
		t.Fatalf("from(6) = %d ops, %v; want none", len(ops), err)
	}
	if _, err := l.from(7); err == nil {
		t.Fatal("from(7), past the end, succeeded")
	}
	// A trim keeps the last segment, where every call so far is.
	if err := l.trim(5); err != nil {
		t.Fatal(err)
	}
	if err := l.trim(6); err == nil {
		t.Fatal("trim(6), past the last call, succeeded")
	}
	ops, err = l.from(1)
	if err != nil {
		t.Fatal(err)
	}
	wantSeqs(t, ops, 1, 5)
}

// TestMirrorLogReadsInBatches reads a log of more than a batch in bounded
// batches.
func TestMirrorLogReadsInBatches(t *testing.T) {
	l := newTestLog(t, t.TempDir())
	appendAll(t, l, 1, 10, mirrorBatchBytes/4)
	next := uint64(1)
	for next <= 10 {
		ops, err := l.from(next)
		if err != nil {
			t.Fatal(err)
		}
		if len(ops) == 0 || len(ops) > 4 {
			t.Fatalf("from(%d) gave %d ops", next, len(ops))
		}
		wantSeqs(t, ops, next, next+uint64(len(ops))-1)
		next += uint64(len(ops))
	}
}

// TestMirrorLogReadsAcrossSegments starts a segment once one is full, and
// reads a batch across the two.
func TestMirrorLogReadsAcrossSegments(t *testing.T) {
	dir := t.TempDir()
	l := newTestLog(t, dir)
	// 300 KiB calls: the 28th fills the first segment, three make a batch.
	appendAll(t, l, 1, 40, 300<<10)
	if names, _ := segmentsIn(t, dir); len(names) != 2 || names[1] != segmentName(29) {
		t.Fatalf("the log's segments are %v, want two, the second from call 29", names)
	}
	ops, err := l.from(28)
	if err != nil {
		t.Fatal(err)
	}
	wantSeqs(t, ops, 28, 30)
	for next := uint64(1); next <= 40; {
		ops, err := l.from(next)
		if err != nil {
			t.Fatal(err)
		}
		wantSeqs(t, ops, next, next+uint64(len(ops))-1)
		next += uint64(len(ops))
	}
}

// TestMirrorLogTrimsWholeSegments removes a segment once a trim passes its
// last call, and never the last segment.
func TestMirrorLogTrimsWholeSegments(t *testing.T) {
	dir := t.TempDir()
	l := newTestLog(t, dir)
	appendAll(t, l, 1, 9, 1<<20) // calls 1 to 8 fill the first segment
	if err := l.trim(7); err != nil {
		t.Fatal(err)
	}
	if ops, err := l.from(1); err != nil || len(ops) == 0 {
		t.Fatalf("from(1) after trim(7) = %d ops, %v; want the first segment kept", len(ops), err)
	}
	if err := l.trim(9); err != nil {
		t.Fatal(err)
	}
	if _, err := l.from(8); !errors.Is(err, errTrimmed) {
		t.Fatalf("from(8) after trim(9) = %v, want errTrimmed", err)
	}
	ops, err := l.from(9)
	if err != nil {
		t.Fatal(err)
	}
	wantSeqs(t, ops, 9, 9)
	if names, _ := segmentsIn(t, dir); len(names) != 1 || names[0] != segmentName(9) {
		t.Fatalf("the log's segments after trim(9) are %v, want the last alone", names)
	}
}

func TestMirrorLogTrimsPastTheCap(t *testing.T) {
	dir := t.TempDir()
	l := newTestLog(t, dir)
	appendAll(t, l, 1, 70, 1<<20)
	if _, err := l.from(1); !errors.Is(err, errTrimmed) {
		t.Fatalf("from(1) past the cap = %v, want errTrimmed", err)
	}
	if ops, err := l.from(70); err != nil || len(ops) != 1 {
		t.Fatalf("from(70) = %d ops, %v; want the last op", len(ops), err)
	}
	if _, size := segmentsIn(t, dir); size > maxMirrorLogBytes {
		t.Fatalf("the log's segments hold %d bytes for a cap of %d", size, maxMirrorLogBytes)
	}
}

func TestMirrorLogSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	l, err := newMirrorLog(dir, 7, true)
	if err != nil {
		t.Fatal(err)
	}
	appendAll(t, l, 1, 6, 4)
	if err := l.close(); err != nil {
		t.Fatal(err)
	}
	id := l.id
	l = reopenTestLog(t, dir)
	if l.last() != 6 || l.id != id || l.number != 7 || !l.fromEmpty {
		t.Fatalf("after reopen, last = %d, ID %s, number %d, from empty %v; want 6, %s, 7, true", l.last(), l.id, l.number, l.fromEmpty, id)
	}
	ops, err := l.from(1)
	if err != nil {
		t.Fatal(err)
	}
	wantSeqs(t, ops, 1, 6)
	appendAll(t, l, 7, 7, 4)
	ops, err = l.from(7)
	if err != nil {
		t.Fatal(err)
	}
	wantSeqs(t, ops, 7, 7)
}

// TestNewMirrorLogReplacesTheOld begins a log over an old one: a new ID, the
// number given, and no call.
func TestNewMirrorLogReplacesTheOld(t *testing.T) {
	dir := t.TempDir()
	old := newTestLog(t, dir)
	appendAll(t, old, 1, 9, 1<<20)
	if err := old.close(); err != nil {
		t.Fatal(err)
	}
	l, err := newMirrorLog(dir, 2, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.close(); err != nil {
		t.Fatal(err)
	}
	l = reopenTestLog(t, dir)
	if l.id == old.id || l.number != 2 || l.fromEmpty || l.last() != 0 {
		t.Fatalf("the new log has ID %s, number %d, from empty %v, last %d; want an ID not %s, 2, false, 0", l.id, l.number, l.fromEmpty, l.last(), old.id)
	}
	if names, _ := segmentsIn(t, dir); len(names) != 1 || names[0] != segmentName(1) {
		t.Fatalf("the new log's segments are %v, want its first alone", names)
	}
}

// TestMirrorLogKeepsItsSequenceOnceTrimmed trims every segment it can, and
// finds the next op still numbered after the last, after a reopen.
func TestMirrorLogKeepsItsSequenceOnceTrimmed(t *testing.T) {
	dir := t.TempDir()
	l, err := newMirrorLog(dir, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	appendAll(t, l, 1, 9, 1<<20)
	if err := l.trim(9); err != nil {
		t.Fatal(err)
	}
	if err := l.close(); err != nil {
		t.Fatal(err)
	}
	l = reopenTestLog(t, dir)
	if l.last() != 9 {
		t.Fatalf("last of a trimmed log after reopen = %d, want 9", l.last())
	}
	appendAll(t, l, 10, 10, 4)
}

// TestMirrorLogOpensATruncatedTailAfterATrim opens a log whose last
// segment, the one a trim leaves, lost every call to a power cut: it keeps
// no call, and the next is numbered from that segment's first.
func TestMirrorLogOpensATruncatedTailAfterATrim(t *testing.T) {
	dir := t.TempDir()
	l, err := newMirrorLog(dir, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	appendAll(t, l, 1, 10, 1<<20)
	if err := l.trim(8); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(l.close(), os.Truncate(filepath.Join(dir, segmentName(9)), 0)); err != nil {
		t.Fatal(err)
	}
	l = reopenTestLog(t, dir)
	if l.last() != 8 {
		t.Fatalf("last after reopen = %d, want 8", l.last())
	}
	if ops, err := l.from(9); err != nil || len(ops) != 0 {
		t.Fatalf("from(9) = %d ops, %v; want none", len(ops), err)
	}
	if _, err := l.from(8); !errors.Is(err, errTrimmed) {
		t.Fatalf("from(8) = %v, want errTrimmed", err)
	}
	appendAll(t, l, 9, 9, 4)
}

// TestMirrorLogRefusesATornCall refuses to open a log whose last call is
// torn.
func TestMirrorLogRefusesATornCall(t *testing.T) {
	dir := t.TempDir()
	l, err := newMirrorLog(dir, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	appendAll(t, l, 1, 3, 4)
	if err := l.close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, segmentName(1)), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{0, 0, 0, 40, 1, 2}); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if l, err := openMirrorLog(dir); err == nil {
		_ = l.close()
		t.Fatal("a log with a torn call opened")
	}
}
