package podman

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/szatmary/homestead/internal/workload"
)

const stamp = "2026-12-10T20:30:00.428833518-08:00"

// k8sLine is a line of a k8s-file log, with its newline.
func k8sLine(stream, tag, text string) string {
	return stamp + " " + stream + " " + tag + " " + text + "\n"
}

// newRun returns a directory with the new logs of a run of container a,
// whose own log then holds appLog.
func newRun(t *testing.T, appLog string) string {
	t.Helper()
	dir := t.TempDir()
	if err := newLogs(dir, "a", nil); err != nil {
		t.Fatal(err)
	}
	write(t, containerLogPath(dir, "a"), appLog)
	return dir
}

// write appends text to the file at path, which it makes if there is none.
func write(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

// rollOver replaces a's own log with one that holds text, as conmon does.
func rollOver(t *testing.T, dir, text string) {
	t.Helper()
	path := containerLogPath(dir, "a")
	write(t, path+".tmp", text)
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
}

func openLog(t *testing.T, dir string, tail int) *runLog {
	t.Helper()
	l, err := openRunLog(dir, "a", tail)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

// wantRead fails the test unless one Read of l gives skipped and the texts
// want.
func wantRead(t *testing.T, l *runLog, skipped bool, want ...string) {
	t.Helper()
	lines, gotSkipped, err := l.Read(workload.LogLimit{})
	if err != nil {
		t.Fatal(err)
	}
	if got := texts(lines); !slices.Equal(got, want) || gotSkipped != skipped {
		t.Errorf("Read = %.200q, skipped %v; want %.200q, skipped %v", got, gotSkipped, want, skipped)
	}
}

func texts(lines []workload.LogLine) []string {
	var out []string
	for _, l := range lines {
		out = append(out, l.Text)
	}
	return out
}

func TestRunLogJoinsPartials(t *testing.T) {
	l := openLog(t, newRun(t, k8sLine("stdout", "P", "hun")+k8sLine("stdout", "F", "ter2")), -1)
	lines, skipped, err := l.Read(workload.LogLimit{})
	if err != nil || skipped || len(lines) != 1 {
		t.Fatalf("Read = %+v, %v, %v; want one line", lines, skipped, err)
	}
	at, _ := time.Parse(time.RFC3339Nano, stamp)
	if got := lines[0]; got.Podman || got.Text != "hunter2" || !got.Time.Equal(at) {
		t.Errorf("the line is %+v, want hunter2 at %v", got, at)
	}
}

// The pieces of the two streams may be mixed: each stream's are joined.
func TestRunLogJoinsEachStream(t *testing.T) {
	l := openLog(t, newRun(t, k8sLine("stdout", "P", "hun")+k8sLine("stderr", "F", "oops")+k8sLine("stdout", "F", "ter2")), -1)
	wantRead(t, l, false, "oops", "hunter2")
}

// Pieces may come in different reads, and split a character.
func TestRunLogJoinsAcrossReads(t *testing.T) {
	dir := newRun(t, k8sLine("stdout", "P", "caf\xc3"))
	l := openLog(t, dir, -1)
	wantRead(t, l, false)
	write(t, containerLogPath(dir, "a"), k8sLine("stdout", "F", "\xa9"))
	wantRead(t, l, false, "café")
}

func TestRunLogPodmansLines(t *testing.T) {
	dir := newRun(t, k8sLine("stdout", "F", "up"))
	write(t, runLogPath(dir, "a"), "pulling\n"+hexID+"\n\ndone\n")
	lines, _, err := openLog(t, dir, -1).Read(workload.LogLimit{})
	want := []workload.LogLine{{Podman: true, Text: "pulling"}, {Podman: true, Text: "done"}}
	if err != nil || len(lines) != 3 || !slices.Equal(lines[:2], want) || lines[2].Podman || lines[2].Text != "up" {
		t.Errorf("Read = %+v, %v; want Podman's two lines, then up", lines, err)
	}
	wantTail := openLog(t, dir, 2)
	wantRead(t, wantTail, false, "done", "up")
	wantRead(t, wantTail, false)
}

func TestRunLogTailDropsSplitLine(t *testing.T) {
	split := k8sLine("stdout", "P", "hun") + k8sLine("stdout", "F", "ter2") + k8sLine("stdout", "F", "next")
	t.Run("the tail holds only the last line", func(t *testing.T) {
		l := openLog(t, newRun(t, split), 1)
		wantRead(t, l, false, "next")
		wantRead(t, l, false)
	})
	// The other stream's whole line doesn't end the split one.
	rest := k8sLine("stderr", "F", "oops") + k8sLine("stdout", "F", "ter2") + k8sLine("stdout", "F", "next") + k8sLine("stderr", "F", "bye")
	t.Run("the window begins after the piece", func(t *testing.T) {
		// What is read begins inside the piece's own line, 5 bytes from its end.
		pad := k8sLine("stdout", "F", strings.Repeat("x", readWindow-5-len(rest)-len(k8sLine("stdout", "F", ""))))
		dir := newRun(t, k8sLine("stdout", "P", "hun")+rest)
		write(t, containerLogPath(dir, "a"), pad)
		l := openLog(t, dir, 10)
		lines, _, err := l.Read(workload.LogLimit{})
		if err != nil {
			t.Fatal(err)
		}
		if got := texts(lines); len(got) != 3 || got[0] != "next" || got[1] != "bye" {
			t.Errorf("Read = %.80q, want next, bye and the long line", got)
		}
	})
	t.Run("the file was started over inside the line", func(t *testing.T) {
		for _, tail := range []int{-1, 10} {
			dir := newRun(t, k8sLine("stdout", "P", "hun"))
			rollOver(t, dir, rest)
			wantRead(t, openLog(t, dir, tail), tail < 0, "next", "bye")
		}
	})
}

func TestRunLogHoldsUnfinishedLine(t *testing.T) {
	whole := k8sLine("stdout", "F", "hunter2")
	for _, tail := range []int{-1, 10} {
		dir := newRun(t, whole[:len(whole)-4])
		l := openLog(t, dir, tail)
		wantRead(t, l, false)
		write(t, containerLogPath(dir, "a"), whole[len(whole)-4:])
		wantRead(t, l, false, "hunter2")
		wantRead(t, l, false)
	}
}

// A file started over in place is told by its size, or its first line. Its
// first line may be the end of a split one, so it is dropped.
func TestRunLogRolledOver(t *testing.T) {
	old := k8sLine("stdout", "F", "one") + k8sLine("stdout", "P", "hun")
	anew := "2026-12-10T20:31:00.1-08:00 stdout F ter2\n" + k8sLine("stdout", "F", "two")
	for name, text := range map[string]string{
		"smaller":            anew,
		"another first line": anew + k8sLine("stdout", "F", "three") + k8sLine("stdout", "F", "four"),
	} {
		t.Run(name, func(t *testing.T) {
			dir := newRun(t, old)
			l := openLog(t, dir, -1)
			wantRead(t, l, false, "one")
			if err := os.WriteFile(containerLogPath(dir, "a"), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			want := []string{"two", "three", "four"}
			wantRead(t, l, true, want[:strings.Count(text, "\n")-1]...)
			wantRead(t, l, false)
		})
	}
}

// conmon starts its log over by renaming a new file into its place: that is
// no restart, and what the old file still holds is read first.
func TestRunLogRolledOverByRename(t *testing.T) {
	dir := newRun(t, k8sLine("stdout", "F", "one"))
	l := openLog(t, dir, -1)
	wantRead(t, l, false, "one")
	write(t, containerLogPath(dir, "a"), k8sLine("stdout", "F", "last")+k8sLine("stdout", "P", "hun"))
	rollOver(t, dir, k8sLine("stdout", "F", "ter2")+k8sLine("stdout", "F", "two"))
	if replaced, err := l.Replaced(); replaced || err != nil {
		t.Errorf("Replaced = %v, %v; want false: the run is the same", replaced, err)
	}
	wantRead(t, l, false, "last")
	wantRead(t, l, true, "two")
	write(t, containerLogPath(dir, "a"), k8sLine("stdout", "F", "three"))
	wantRead(t, l, false, "three")
}

func TestRunLogReplaced(t *testing.T) {
	dir := newRun(t, k8sLine("stdout", "F", "one"))
	l := openLog(t, dir, -1)
	if replaced, err := l.Replaced(); replaced || err != nil {
		t.Errorf("Replaced before = %v, %v; want false", replaced, err)
	}
	old, err := os.OpenFile(containerLogPath(dir, "a"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if err := newLogs(dir, "a", nil); err != nil {
		t.Fatal(err)
	}
	write(t, containerLogPath(dir, "a"), k8sLine("stdout", "F", "the new run"))
	if replaced, err := l.Replaced(); !replaced || err != nil {
		t.Errorf("Replaced = %v, %v; want true", replaced, err)
	}
	if _, err := old.WriteString(k8sLine("stdout", "F", "last words")); err != nil {
		t.Fatal(err)
	}
	wantRead(t, l, false, "one", "last words")
	wantRead(t, l, false)
}

func TestRunLogSkipsBadLine(t *testing.T) {
	l := openLog(t, newRun(t, "garbage\n\n"+k8sLine("stdout", "X", "x")+"yesterday stdout F x\n"+k8sLine("other", "F", "x")+k8sLine("stdout", "F", "bad \xff byte")), -1)
	wantRead(t, l, false, "bad \xff byte") // Follower makes it UTF-8, once blanked
}

// A line too long to hold is dropped whole, never cut before it is blanked.
func TestRunLogDropsAnEndlessLine(t *testing.T) {
	dir := newRun(t, strings.Repeat(k8sLine("stdout", "P", strings.Repeat("x", 8000)), 1+maxLine/8000)+k8sLine("stdout", "F", "end")+k8sLine("stdout", "F", "next"))
	write(t, runLogPath(dir, "a"), strings.Repeat("y", readChunk+10)+"\nwhy\n")
	l := openLog(t, dir, -1)
	var got []string
	skips := 0
	for range 10 {
		lines, skipped, err := l.Read(workload.LogLimit{})
		if err != nil {
			t.Fatal(err)
		}
		if skipped {
			skips++
		}
		got = append(got, texts(lines)...)
	}
	if !slices.Equal(got, []string{"why", "next"}) || skips == 0 {
		t.Errorf("read %.100q, skipped %d times; want why and next, and a skip", got, skips)
	}
}

func TestOpenRunLogWithNoFiles(t *testing.T) {
	if _, err := openRunLog(t.TempDir(), "a", 10); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("openRunLog = %v, want fs.ErrNotExist", err)
	}
}

// resume returns a RunLog that reads on where l has read to.
func resume(t *testing.T, dir string, l *runLog) *runLog {
	t.Helper()
	r, err := resumeRunLog(dir, "a", l.Position())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func TestRunLogResumes(t *testing.T) {
	dir := newRun(t, k8sLine("stdout", "F", "one"))
	write(t, runLogPath(dir, "a"), "pulled\n")
	l := openLog(t, dir, -1)
	wantRead(t, resume(t, dir, l), false, "pulled", "one") // from where nothing was read yet
	wantRead(t, l, false, "pulled", "one")
	r := resume(t, dir, l)
	wantRead(t, r, false)
	write(t, containerLogPath(dir, "a"), k8sLine("stdout", "F", "two"))
	write(t, runLogPath(dir, "a"), "died\n")
	wantRead(t, r, false, "died", "two")
	wantRead(t, resume(t, dir, l), false, "died", "two")
	wantRead(t, resume(t, dir, r), false)
}

// A line that the position splits is given whole, once, and no line that was
// given already, though it came between the pieces.
func TestRunLogResumesInsideASplitLine(t *testing.T) {
	dir := newRun(t, k8sLine("stdout", "P", "hun")+k8sLine("stderr", "F", "oops"))
	l := openLog(t, dir, -1)
	wantRead(t, l, false, "oops")
	r := resume(t, dir, l)
	write(t, containerLogPath(dir, "a"), k8sLine("stdout", "F", "ter2")+k8sLine("stdout", "F", "next"))
	wantRead(t, r, false, "hunter2", "next")
}

// The rest of one of Podman's lines too long to be read stays dropped.
func TestRunLogResumesInsideAnEndlessLine(t *testing.T) {
	dir := newRun(t, "")
	write(t, runLogPath(dir, "a"), strings.Repeat("x", readChunk+10))
	l := openLog(t, dir, -1)
	wantRead(t, l, true)
	r := resume(t, dir, l)
	write(t, runLogPath(dir, "a"), "hunter2\nnext\n")
	wantRead(t, r, false, "next")
}

// Podman started the container's log over since: lines may be missing, and
// the new file may begin inside one.
func TestRunLogResumesAfterARollover(t *testing.T) {
	dir := newRun(t, k8sLine("stdout", "F", "one"))
	l := openLog(t, dir, -1)
	wantRead(t, l, false, "one")
	rollOver(t, dir, k8sLine("stdout", "F", "ter2")+k8sLine("stdout", "F", "two"))
	r := resume(t, dir, l)
	wantRead(t, r, true, "two")
	write(t, containerLogPath(dir, "a"), k8sLine("stdout", "F", "three"))
	r = resume(t, dir, r)
	wantRead(t, r, false, "three")
}

func TestRunLogResumeOfAnotherRun(t *testing.T) {
	for name, podman := range map[string]string{"with lines of Podman's": "pulled\n", "with none": ""} {
		t.Run(name, func(t *testing.T) {
			dir := newRun(t, k8sLine("stdout", "F", "one"))
			write(t, runLogPath(dir, "a"), podman)
			l := openLog(t, dir, -1)
			l.Read(workload.LogLimit{})
			from := l.Position()
			l.Close() // so that the new files may get the old ones' inodes
			if err := newLogs(dir, "a", nil); err != nil {
				t.Fatal(err)
			}
			write(t, containerLogPath(dir, "a"), strings.Replace(k8sLine("stdout", "F", "one"), "20:30", "20:31", 1))
			if _, err := resumeRunLog(dir, "a", from); !errors.Is(err, workload.ErrOtherRun) {
				t.Errorf("resumeRunLog = %v, want ErrOtherRun", err)
			}
		})
	}
}

// The position names no text of the log, which may hold a secret's value.
func TestRunLogPositionHoldsNoText(t *testing.T) {
	dir := newRun(t, k8sLine("stdout", "F", "hunter2")+k8sLine("stdout", "P", "hunter2"))
	write(t, runLogPath(dir, "a"), "hunter2\n")
	l := openLog(t, dir, -1)
	wantRead(t, l, false, "hunter2", "hunter2")
	if p := string(l.Position()); strings.Contains(p, "hunter2") || strings.Contains(p, "aHVudGVyMg") {
		t.Errorf("the position is %q", p)
	}
}

func TestRunLogReadsNoMoreThanTheLimit(t *testing.T) {
	dir := newRun(t, k8sLine("stdout", "F", "one")+k8sLine("stdout", "F", "two")+k8sLine("stdout", "F", "three"))
	write(t, runLogPath(dir, "a"), "pulled\nmade\n")
	l := openLog(t, dir, -1)
	for _, want := range [][]string{{"pulled", "made"}, {"one"}, {"two", "three"}, nil} { // the first line of the container's log is the start's
		lines, skipped, err := l.Read(workload.LogLimit{Lines: 2, Bytes: 1 << 20})
		if err != nil || skipped || !slices.Equal(texts(lines), want) {
			t.Errorf("Read = %q, %v, %v; want %q", texts(lines), skipped, err, want)
		}
	}
	write(t, containerLogPath(dir, "a"), k8sLine("stdout", "F", strings.Repeat("x", 100))+k8sLine("stdout", "F", "after"))
	lines, _, err := l.Read(workload.LogLimit{Lines: 10, Bytes: 50})
	if err != nil || len(lines) != 1 || len(lines[0].Text) != 100 {
		t.Errorf("Read of at most 50 bytes = %q, %v; want the one line", texts(lines), err)
	}
}

// Each start keeps the record of its logs beside them, or leaves the last
// one's; and one that fails to leaves no logs beside the last one's.
func TestLogRecord(t *testing.T) {
	dir := newRun(t, k8sLine("stdout", "F", "one"))
	want := func(want *workload.LogRecord) {
		t.Helper()
		got, err := readLogRecord(dir, "a")
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("the record is %+v, %v; want %+v", got, err, want)
		}
	}
	want(nil)
	record := &workload.LogRecord{
		Created: time.Date(2026, 12, 10, 20, 30, 0, 428833518, time.UTC),
		Secrets: []workload.SecretUse{{Name: "a/TOKEN", Target: "/run/token", ValueID: "1", File: true, Mode: 0o400}},
	}
	for _, r := range []*workload.LogRecord{record, nil} {
		if err := newLogs(dir, "a", r); err != nil {
			t.Fatal(err)
		}
		want(record)
	}

	write(t, containerLogPath(dir, "a"), k8sLine("stdout", "F", "with the first value"))
	if err := os.Remove(logRecordPath(dir, "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(logRecordPath(dir, "a"), "in the way"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := newLogs(dir, "a", record); err == nil {
		t.Fatal("newLogs worked with its record not written")
	}
	if _, err := openRunLog(dir, "a", -1); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("openRunLog after that = %v, want no logs", err)
	}
	if _, err := readLogRecord(dir, "a"); err == nil {
		t.Error("a record that can't be read is no error")
	}
}

// A run whose lines aren't read yet starts its log over, twice, and ends: the
// first file and the newest are still read once a start has deleted them, and
// no file is left open.
func TestRunLogKeepsUp(t *testing.T) {
	dir := newRun(t, k8sLine("stdout", "F", "one"))
	// The next file opened gets the lowest free descriptor.
	free := func() uintptr {
		f, err := os.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		return f.Fd()
	}
	before := free()
	l, err := openRunLog(dir, "a", -1)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"two", "three"} {
		rollOver(t, dir, k8sLine("stdout", "F", "cut")+k8sLine("stdout", "F", text))
		if err := l.KeepUp(); err != nil {
			t.Fatal(err)
		}
	}
	write(t, containerLogPath(dir, "a"), k8sLine("stdout", "F", "last words"))
	if err := newLogs(dir, "a", nil); err != nil {
		t.Fatal(err)
	}
	if err := l.KeepUp(); err != nil {
		t.Fatal(err)
	}
	wantRead(t, l, false, "one")
	wantRead(t, l, true, "three", "last words")
	wantRead(t, l, false)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	l, err = openRunLog(dir, "a", -1)
	if err != nil {
		t.Fatal(err)
	}
	rollOver(t, dir, "")
	if err := errors.Join(l.KeepUp(), l.Close()); err != nil {
		t.Fatal(err)
	}
	if after := free(); after != before {
		t.Errorf("the next descriptor is %d, was %d: a file was left open", after, before)
	}
}

// Before a file that names other secrets takes the place of one, the record
// of the logs is marked, and stays so though the first file comes back, until
// a start.
func TestWriteContainerMarksTheLogs(t *testing.T) {
	dir, logDir := t.TempDir(), t.TempDir()
	secrets := []workload.SecretUse{{Name: "a/TOKEN", Target: "TOKEN", ValueID: "1"}}
	put := func(text string, uses []workload.SecretUse, want *workload.LogRecord) {
		t.Helper()
		if _, err := writeContainer(dir, logDir, workload.Spec{Name: "a", Secrets: uses}, []byte(Header+"\n"+text)); err != nil {
			t.Fatal(err)
		}
		got, err := readLogRecord(logDir, "a")
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("after %q the record is %+v, %v; want %+v", text, got, err, want)
		}
	}
	started := func(record workload.LogRecord) {
		t.Helper()
		if err := newLogs(logDir, "a", &record); err != nil {
			t.Fatal(err)
		}
	}
	put("one", secrets, nil)                              // there was no run
	put("one", secrets, nil)                              // the same file: a run with no record is left alone
	put("two", secrets, &workload.LogRecord{Mixed: true}) // which secrets the first file named isn't known

	started(workload.LogRecord{Secrets: secrets})
	put("three", secrets, &workload.LogRecord{Secrets: secrets})
	put("four", nil, &workload.LogRecord{Secrets: secrets, Mixed: true})
	put("three", secrets, &workload.LogRecord{Secrets: secrets, Mixed: true})
	started(workload.LogRecord{Secrets: secrets})
	put("three", secrets, &workload.LogRecord{Secrets: secrets})

	if err := os.WriteFile(logRecordPath(logDir, "a"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	put("five", secrets, &workload.LogRecord{Mixed: true})

	// A record that can't be marked keeps the file from being written.
	if err := os.Remove(logRecordPath(logDir, "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(logRecordPath(logDir, "a"), "in the way"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := writeContainer(dir, logDir, workload.Spec{Name: "a"}, []byte(Header+"\nsix")); err == nil {
		t.Error("the file was written, and the record not marked")
	}
	if b, err := os.ReadFile(filepath.Join(dir, fileName("a"))); err != nil || string(b) != Header+"\nfive" {
		t.Errorf("the file is %q, %v; want it as it was", b, err)
	}
}
