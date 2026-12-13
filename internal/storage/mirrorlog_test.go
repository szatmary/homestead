package storage

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// writeOp is a logged WRITE of data, at seq.
func writeOp(seq uint64, data []byte) *pb.MirrorOp {
	return &pb.MirrorOp{Generation: 1, Seq: seq, Call: &pb.FileCallRequest{Op: pb.FileOp_FILE_OP_WRITE, Handle: 7, Offset: int64(seq), Data: data}}
}

func openTestLog(t *testing.T, dir string) *mirrorLog {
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

func TestMirrorLogAppendsAndReadsFrom(t *testing.T) {
	l := openTestLog(t, t.TempDir())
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
	if err := l.trim(2); err != nil {
		t.Fatal(err)
	}
	if _, err := l.from(2); !errors.Is(err, errTrimmed) {
		t.Fatalf("from(2) after trim(2) = %v, want errTrimmed", err)
	}
	ops, err = l.from(3)
	if err != nil {
		t.Fatal(err)
	}
	wantSeqs(t, ops, 3, 5)
}

// TestMirrorLogReadsInBatches reads a log of more than a batch in bounded
// batches.
func TestMirrorLogReadsInBatches(t *testing.T) {
	l := openTestLog(t, t.TempDir())
	data := make([]byte, mirrorBatchBytes/4)
	for seq := uint64(1); seq <= 10; seq++ {
		if err := l.append(writeOp(seq, data)); err != nil {
			t.Fatal(err)
		}
	}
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

func TestMirrorLogTrimsPastTheCap(t *testing.T) {
	dir := t.TempDir()
	l := openTestLog(t, dir)
	data := make([]byte, 1<<20)
	var seq uint64
	for seq = 1; seq <= 70; seq++ {
		if err := l.append(writeOp(seq, data)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := l.from(1); !errors.Is(err, errTrimmed) {
		t.Fatalf("from(1) past the cap = %v, want errTrimmed", err)
	}
	if ops, err := l.from(70); err != nil || len(ops) != 1 {
		t.Fatalf("from(70) = %d ops, %v; want the last op", len(ops), err)
	}
	info, err := os.Stat(filepath.Join(dir, mirrorOpsFile))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 2*maxMirrorLogBytes+mirrorCompactBytes {
		t.Fatalf("the log's file holds %d bytes for a cap of %d", info.Size(), maxMirrorLogBytes)
	}
}

func TestMirrorLogSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	l, err := openMirrorLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	for seq := uint64(1); seq <= 6; seq++ {
		if err := l.append(writeOp(seq, []byte("data"))); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.trim(2); err != nil {
		t.Fatal(err)
	}
	if err := l.close(); err != nil {
		t.Fatal(err)
	}
	// A record torn by a crash, after the last whole one.
	f, err := os.OpenFile(filepath.Join(dir, mirrorOpsFile), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{0, 0, 0, 40, 1, 2}); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	l = openTestLog(t, dir)
	if l.last() != 6 {
		t.Fatalf("last after reopen = %d, want 6", l.last())
	}
	if _, err := l.from(2); !errors.Is(err, errTrimmed) {
		t.Fatalf("from(2) after reopen = %v, want errTrimmed", err)
	}
	ops, err := l.from(3)
	if err != nil {
		t.Fatal(err)
	}
	wantSeqs(t, ops, 3, 6)
	if err := l.append(writeOp(7, nil)); err != nil {
		t.Fatal(err)
	}
	ops, err = l.from(7)
	if err != nil {
		t.Fatal(err)
	}
	wantSeqs(t, ops, 7, 7)
}

// TestMirrorLogKeepsItsSequenceOnceEmpty trims every op, past a compaction,
// and finds the next op still numbered after the last, after a reopen.
func TestMirrorLogKeepsItsSequenceOnceEmpty(t *testing.T) {
	dir := t.TempDir()
	l, err := openMirrorLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 1<<20)
	for seq := uint64(1); seq <= 6; seq++ {
		if err := l.append(writeOp(seq, data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.trim(6); err != nil {
		t.Fatal(err)
	}
	if err := l.close(); err != nil {
		t.Fatal(err)
	}
	l = openTestLog(t, dir)
	if l.last() != 6 {
		t.Fatalf("last of an emptied log after reopen = %d, want 6", l.last())
	}
	if err := l.append(writeOp(7, nil)); err != nil {
		t.Fatal(err)
	}
}
