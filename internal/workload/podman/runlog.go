package podman

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/szatmary/homestead/internal/workload"
)

const (
	// readChunk is the most of one log that is read at a time: of two, 1 MiB.
	readChunk = 512 << 10
	// maxLine is the longest line of the container's that is joined; a
	// longer one, and one of Podman's longer than readChunk, is dropped
	// whole, since a secret's value may be anywhere in it.
	maxLine = 1 << 20
	// headBytes is how much of a log's start is kept to tell that it was
	// started over: more than the time of its first line written by conmon.
	headBytes = 128

	// startLine is the first line of the container's own log as a start
	// makes it: a line with no text, of a time that conmon, which writes
	// fractions of a second, never does. Podman starts the log over once it
	// is full, maybe inside a long line: a log without startLine may begin
	// with the end of a line, whose start is gone.
	startLine = "1970-01-01T00:00:00Z stdout F "
)

// newLogs gives the container name new log files in dir, in place of those
// it has, once the unit has stopped (engine.Start), and record, if it isn't
// nil, as theirs. A runLog open on the old ones can still read them to their
// end.
//
// The old files are gone, on the disk too, before their record changes, so
// that no crash leaves the new one beside them. Podman's is made first, which
// tells a start from Podman starting the container's own over
// (runLog.KeepUp).
func newLogs(dir, name string, record *workload.LogRecord) error {
	podman, app := runLogPath(dir, name), containerLogPath(dir, name)
	for _, path := range []string{podman, app} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove the last run's %s: %w", filepath.Base(path), err)
		}
	}
	if record != nil {
		if err := syncDir(dir); err != nil {
			return fmt.Errorf("remove the last run's logs: %w", err)
		}
		if err := writeLogRecord(dir, name, *record); err != nil {
			return err
		}
	}
	if err := os.WriteFile(podman, nil, 0o600); err != nil {
		return fmt.Errorf("make %s: %w", filepath.Base(podman), err)
	}
	return replaceFile(app, []byte(startLine+"\n")) // never there without startLine: a runLog may look now
}

func writeLogRecord(dir, name string, record workload.LogRecord) error {
	b, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode what the logs of %s are of: %w", name, err)
	}
	return replaceFile(logRecordPath(dir, name), b)
}

func readLogRecord(dir, name string) (*workload.LogRecord, error) {
	path := logRecordPath(dir, name)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	record := &workload.LogRecord{}
	if err := json.Unmarshal(b, record); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return record, nil
}

// mixLogs makes the record of the logs of s in dir Mixed, on the disk too,
// before a file of s is written, if it should be (workload.LogRecord.MayMix).
// hadFile is whether another file is there: with neither a file nor a record,
// there was no run. A record that can't be read is replaced, as nothing is
// known of the logs.
func mixLogs(dir string, s workload.Spec, hadFile bool) error {
	record, err := readLogRecord(dir, s.Name)
	switch {
	case err != nil:
		record = &workload.LogRecord{}
	case record == nil && !hadFile, record != nil && (record.Mixed || !record.MayMix(s)):
		return nil
	case record == nil:
		record = &workload.LogRecord{}
	}
	record.Mixed = true
	if err := writeLogRecord(dir, s.Name, *record); err != nil {
		return err
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("mark the logs of %s: %w", s.Name, err)
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// runLog is the workload.RunLog of a container's two log files.
type runLog struct {
	podman, app *logFile
	next        *logFile // the newest that Podman started app over with; nil while app is in place
	joiner      joiner
	tail        []workload.LogLine // the lines the first Read returns
	skipped     bool               // lines may be missing before the next
}

// openRunLog opens the logs of the container name in dir, to read from
// their last tail lines in all, Podman's first, or from their start if tail
// is negative.
func openRunLog(dir, name string, tail int) (*runLog, error) {
	l, err := openFiles(dir, name)
	if err != nil {
		return nil, err
	}
	if err := l.begin(tail); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// resumeRunLog opens the logs of the container name in dir, to read on from
// where another runLog was at from (Engine.ResumeLog).
func resumeRunLog(dir, name string, from workload.LogPosition) (*runLog, error) {
	var p position
	if err := json.Unmarshal([]byte(from), &p); err != nil {
		return nil, fmt.Errorf("the position %q: %w", from, err)
	}
	l, err := openFiles(dir, name)
	if err != nil {
		return nil, err
	}
	if err := l.resume(p); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

func openFiles(dir, name string) (*runLog, error) {
	podman, err := openLogFile(runLogPath(dir, name))
	if err != nil {
		return nil, err
	}
	app, err := openLogFile(containerLogPath(dir, name))
	if err != nil {
		podman.close()
		return nil, err
	}
	// A start replaces Podman's first (newLogs): app is of the same run if
	// Podman's is still there. If not, the start hasn't made its files yet, or
	// has just: there are none to open now.
	l := &runLog{podman: podman, app: app}
	same, err := podman.inPlace()
	if err == nil && !same {
		err = fmt.Errorf("open the logs of %s during a start: %w", name, fs.ErrNotExist)
	}
	if err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// position is a workload.LogPosition, as JSON.
type position struct{ Podman, App filePosition }

// filePosition is how far a logFile has read, and which file it is: its
// inode, which another file may get once it is gone, and its first bytes,
// as the length and SHA-256 of the logFile's head.
type filePosition struct {
	Inode  uint64
	Head   int
	SHA256 []byte
	Offset int64
	Inside bool // logFile.inside
}

func (l *runLog) Position() workload.LogPosition {
	b, err := json.Marshal(position{Podman: l.podman.position(), App: l.app.position()})
	if err != nil {
		panic(fmt.Sprintf("podman: encode a position: %v", err)) // nothing in it can fail
	}
	return workload.LogPosition(b)
}

// resume goes to from. The container's own log is read again up to there,
// and what it gives is dropped: the joiner then has the pieces of each line
// that isn't finished, as it had at from.
func (l *runLog) resume(from position) error {
	same, err := l.podman.is(from.Podman)
	if err != nil {
		return err
	}
	if !same {
		return workload.ErrOtherRun
	}
	l.podman.offset, l.podman.inside = from.Podman.Offset, from.Podman.Inside
	if same, err = l.app.is(from.App); err != nil {
		return err
	}
	whole, err := l.app.startsRun()
	if err != nil {
		return err
	}
	l.joiner = joiner{inside: !whole}
	if !same {
		if whole {
			return workload.ErrOtherRun
		}
		l.skipped = true
		return nil
	}
	for l.app.offset < from.App.Offset {
		_, _, more, err := l.readApp(min(readChunk, from.App.Offset-l.app.offset), workload.LogLimit{})
		if err != nil {
			return err
		}
		if !more {
			return workload.ErrOtherRun // it was started over as it was read
		}
	}
	return nil
}

// begin finds where to start: at the logs' start, or, for a tail, at the
// end of what they hold now, whose last lines it keeps. At most the last
// readWindow bytes of each are read, which hold all of the container's own,
// as Podman caps it.
func (l *runLog) begin(tail int) error {
	whole, err := l.app.startsRun()
	if err != nil {
		return err
	}
	l.joiner = joiner{inside: !whole}
	if tail < 0 {
		l.skipped = !whole
		return nil
	}
	if _, err := l.podman.seekEnd(readWindow); err != nil {
		return err
	}
	cut, err := l.app.seekEnd(readWindow)
	if err != nil {
		return err
	}
	l.joiner.inside = !whole || cut
	podman, _, _, err := l.readPodman(readWindow, workload.LogLimit{})
	if err != nil {
		return err
	}
	app, _, _, err := l.readApp(readWindow, workload.LogLimit{})
	if err != nil {
		return err
	}
	lines := append(podman, app...)
	l.tail = lines[max(0, len(lines)-tail):]
	return nil
}

func (l *runLog) Read(limit workload.LogLimit) (lines []workload.LogLine, skipped bool, err error) {
	if len(l.tail) > 0 {
		lines, l.tail = l.tail, nil
		return lines, false, nil
	}
	// First: what is read next is then all that the old file holds.
	if err := l.KeepUp(); err != nil {
		return nil, false, err
	}
	skipped = l.skipped
	l.skipped = false
	for {
		lines, podmanLost, morePodman, err := l.readPodman(readChunk, limit)
		if err != nil {
			return nil, false, err
		}
		bytes := 0
		for _, line := range lines {
			bytes += len(line.Text)
		}
		var appLost, moreApp bool
		if rest, full := limit.Less(len(lines), bytes); !full {
			var app []workload.LogLine
			if app, appLost, moreApp, err = l.readApp(readChunk, rest); err != nil {
				return nil, false, err
			}
			lines = append(lines, app...)
		}
		skipped = skipped || podmanLost || appLost
		if len(lines) > 0 || skipped {
			return lines, skipped, nil
		}
		if morePodman || moreApp {
			continue
		}
		if l.next == nil {
			return nil, false, nil
		}
		// The new file may begin inside a line, and others may have come and
		// gone between the two.
		if err := l.app.close(); err != nil {
			return nil, false, err
		}
		l.app, l.next, l.joiner = l.next, nil, joiner{inside: true}
		skipped = true
	}
}

// KeepUp opens the container's log if Podman has started it over: conmon
// renames a new file into its place. Podman's own log is then still the one
// open here: a start replaces it before the container's (newLogs), so it is
// looked at after the container's is opened.
func (l *runLog) KeepUp() error {
	newest := l.app
	if l.next != nil {
		newest = l.next
	}
	other, err := newest.replaced()
	if err != nil || !other {
		return err
	}
	app, err := openLogFile(l.app.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // a start, or a removal, has begun
	}
	if err != nil {
		return err
	}
	same, err := l.podman.inPlace()
	if err != nil || !same {
		return errors.Join(err, app.close())
	}
	passed := l.next
	l.next = app
	if passed != nil {
		return passed.close()
	}
	return nil
}

// Replaced says whether a start has made new logs: Podman's own is another
// file then. The container's is one also when Podman starts it over.
func (l *runLog) Replaced() (bool, error) { return l.podman.replaced() }

func (l *runLog) Close() error {
	err := errors.Join(l.podman.close(), l.app.close())
	if l.next != nil {
		err = errors.Join(err, l.next.close())
	}
	return err
}

// readPodman reads at most chunk bytes of Podman's log, and returns its
// lines, no more than limit, but for empty ones and the container IDs that
// Podman prints. lost says that a line was dropped, or the file started over;
// more, that something was read.
func (l *runLog) readPodman(chunk int64, limit workload.LogLimit) (lines []workload.LogLine, lost, more bool, err error) {
	raw, lost, _, more, err := l.podman.read(chunk, limit)
	for _, line := range raw {
		if line != "" && !containerID.MatchString(line) {
			lines = append(lines, workload.LogLine{Podman: true, Text: line})
		}
	}
	return lines, lost, more, err
}

// readApp is readPodman for the container's own log, whose split lines it
// joins. It leaves out a line that isn't of the k8s-file format.
func (l *runLog) readApp(chunk int64, limit workload.LogLimit) (lines []workload.LogLine, lost, more bool, err error) {
	raw, lost, over, more, err := l.app.read(chunk, limit)
	if err != nil {
		return nil, false, false, err
	}
	if over {
		l.joiner = joiner{inside: true}
	}
	for _, line := range raw {
		if line == startLine {
			continue
		}
		joined, ok, dropped := l.joiner.add(line)
		if ok {
			lines = append(lines, joined)
		}
		lost = lost || dropped
	}
	return lines, lost, more, nil
}

// joiner joins the pieces that conmon splits a line of the container's
// into: P ones, then one F. The two streams' pieces may be mixed.
type joiner struct {
	// inside is whether the log may have been read from inside a line: each
	// stream's pieces are then dropped, through its first F.
	inside         bool
	stdout, stderr stream
}

// stream is the line of one stream that has not ended yet.
type stream struct {
	begun bool // a line has been seen since the joiner began
	drop  bool // the line is dropped
	time  time.Time
	text  []byte
}

// add takes the next line of the log, and returns the line it ends, if ok.
// dropped says that a line grew too long, and is dropped.
func (j *joiner) add(line string) (joined workload.LogLine, ok, dropped bool) {
	f, ok := k8sFields(line)
	if !ok {
		return joined, false, false
	}
	at, err := time.Parse(time.RFC3339Nano, f[0])
	if err != nil {
		return joined, false, false
	}
	var s *stream
	switch f[1] {
	case "stdout":
		s = &j.stdout
	case "stderr":
		s = &j.stderr
	default:
		return joined, false, false
	}
	if !s.begun {
		s.begun, s.drop = true, j.inside
	}
	if s.text == nil {
		s.time = at
	}
	if !s.drop && len(s.text)+len(f[3]) > maxLine {
		s.drop, s.text, dropped = true, nil, true
	}
	if !s.drop {
		s.text = append(s.text, f[3]...)
	}
	if f[2] == "P" {
		return joined, false, dropped
	}
	joined, ok = workload.LogLine{Time: s.time, Text: string(s.text)}, !s.drop
	*s = stream{begun: true}
	return joined, ok, dropped
}

// logFile reads the whole lines of a file that another process appends to.
type logFile struct {
	path   string
	file   *os.File
	inode  uint64
	offset int64  // all before it is read
	head   []byte // the file's first bytes, at most headBytes
	inside bool   // offset is inside a line whose start wasn't read: the rest is dropped
}

func openLogFile(path string) (*logFile, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return &logFile{path: path, file: file, inode: uint64(info.Sys().(*syscall.Stat_t).Ino)}, nil
}

func (f *logFile) position() filePosition {
	sum := sha256.Sum256(f.head)
	return filePosition{Inode: f.inode, Head: len(f.head), SHA256: sum[:], Offset: f.offset, Inside: f.inside}
}

// is says whether p is a position in the file as it is now.
func (f *logFile) is(p filePosition) (bool, error) {
	info, err := f.file.Stat()
	if err != nil {
		return false, err
	}
	head, err := f.at(0, int64(p.Head))
	if err != nil {
		return false, err
	}
	sum := sha256.Sum256(head)
	return f.inode == p.Inode && info.Size() >= p.Offset && bytes.Equal(sum[:], p.SHA256), nil
}

func (f *logFile) close() error { return f.file.Close() }

// startsRun says whether the file is as a start made it, with startLine.
func (f *logFile) startsRun() (bool, error) {
	start, err := f.at(0, int64(len(startLine)+1))
	return string(start) == startLine+"\n", err
}

// at returns the n bytes at offset, or as many as there are.
func (f *logFile) at(offset, n int64) ([]byte, error) {
	b := make([]byte, n)
	got, err := f.file.ReadAt(b, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return b[:got], nil
}

// seekEnd goes to the last n bytes of the file, if it has more: cut says so.
func (f *logFile) seekEnd(n int64) (cut bool, err error) {
	info, err := f.file.Stat()
	if err != nil || info.Size() <= n {
		return false, err
	}
	f.offset, f.inside = info.Size()-n, true
	return true, nil
}

// inPlace says whether the file at the path is this one, and replaced
// whether it is another: neither, if there is none.
func (f *logFile) inPlace() (bool, error) {
	same, _, err := f.compare()
	return same, err
}

func (f *logFile) replaced() (bool, error) {
	same, exists, err := f.compare()
	return exists && !same, err
}

func (f *logFile) compare() (same, exists bool, err error) {
	now, err := os.Stat(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	open, err := f.file.Stat()
	if err != nil {
		return false, false, err
	}
	return os.SameFile(now, open), true, nil
}

// read reads at most chunk bytes, and returns the whole lines in them, no
// more than limit, with no line ending. A line that isn't finished is left
// for later. over says that the file was started over in place, as a smaller
// size or another first line tells, and is read from its start; lost, that it
// was, or that a line longer than chunk is dropped; more, that something was
// read.
func (f *logFile) read(chunk int64, limit workload.LogLimit) (lines []string, lost, over, more bool, err error) {
	info, err := f.file.Stat()
	if err != nil {
		return nil, false, false, false, err
	}
	head, err := f.at(0, headBytes)
	if err != nil {
		return nil, false, false, false, err
	}
	if info.Size() < f.offset || !bytes.HasPrefix(head, f.head) {
		f.offset, f.inside, over = 0, false, true
	}
	f.head = head
	data, err := f.at(f.offset, min(chunk, max(0, info.Size()-f.offset)))
	if err != nil {
		return nil, false, false, false, err
	}
	end := wholeLines(data, limit)
	switch {
	case end > 0:
		data = data[:end]
	case int64(len(data)) == chunk: // none of a line's ends: too long
		lost, f.inside = !f.inside, true
		f.offset += chunk
		return nil, lost || over, over, true, nil
	default:
		return nil, over, over, false, nil
	}
	f.offset += int64(end)
	if f.inside {
		_, data, _ = bytes.Cut(data, []byte("\n"))
		f.inside = false
	}
	for line := range strings.Lines(string(data)) {
		lines = append(lines, strings.TrimRight(line, "\r\n"))
	}
	return lines, over, over, true, nil
}

// wholeLines is how many bytes the whole lines that data begins with take, of
// which it counts no more than limit.
func wholeLines(data []byte, limit workload.LogLimit) int {
	if limit == (workload.LogLimit{}) {
		return bytes.LastIndexByte(data, '\n') + 1
	}
	end := 0
	for n := 0; n < limit.Lines && end < limit.Bytes; n++ {
		i := bytes.IndexByte(data[end:], '\n')
		if i < 0 {
			break
		}
		end += i + 1
	}
	return end
}
