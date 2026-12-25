package podman

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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
// it has, once the unit has stopped (engine.Start). A runLog open on the old
// ones can still read them to their end.
// Podman's is replaced first, which tells a start from Podman starting the
// container's own over (runLog.rolled).
func newLogs(dir, name string) error {
	for _, log := range []struct{ path, content string }{
		{runLogPath(dir, name), ""},
		{containerLogPath(dir, name), startLine + "\n"},
	} {
		if err := os.Remove(log.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove the last run's %s: %w", filepath.Base(log.path), err)
		}
		if err := os.WriteFile(log.path, []byte(log.content), 0o600); err != nil {
			return fmt.Errorf("make %s: %w", filepath.Base(log.path), err)
		}
	}
	return nil
}

// runLog is the workload.RunLog of a container's two log files.
type runLog struct {
	podman, app *logFile
	joiner      joiner
	tail        []workload.LogLine // the lines the first Read returns
	skipped     bool               // lines may be missing before the next
}

// openRunLog opens the logs of the container name in dir, to read from
// their last tail lines in all, Podman's first, or from their start if tail
// is negative.
func openRunLog(dir, name string, tail int) (*runLog, error) {
	podman, err := openLogFile(runLogPath(dir, name))
	if err != nil {
		return nil, err
	}
	app, err := openLogFile(containerLogPath(dir, name))
	if err != nil {
		podman.close()
		return nil, err
	}
	l := &runLog{podman: podman, app: app}
	if err := l.begin(tail); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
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
	podman, _, _, err := l.readPodman(readWindow)
	if err != nil {
		return err
	}
	app, _, _, err := l.readApp(readWindow)
	if err != nil {
		return err
	}
	lines := append(podman, app...)
	l.tail = lines[max(0, len(lines)-tail):]
	return nil
}

func (l *runLog) Read() ([]workload.LogLine, bool, error) {
	if len(l.tail) > 0 {
		lines := l.tail
		l.tail = nil
		return lines, false, nil
	}
	// Asked first: what is read next is then all that the old file holds.
	rolled, err := l.rolled()
	if err != nil {
		return nil, false, err
	}
	skipped := l.skipped
	l.skipped = false
	for {
		lines, podmanLost, morePodman, err := l.readPodman(readChunk)
		if err != nil {
			return nil, false, err
		}
		app, appLost, moreApp, err := l.readApp(readChunk)
		if err != nil {
			return nil, false, err
		}
		lines = append(lines, app...)
		skipped = skipped || podmanLost || appLost
		if len(lines) > 0 || skipped {
			if rolled != nil {
				return lines, skipped, rolled.close() // the next Read goes on to it
			}
			return lines, skipped, nil
		}
		if morePodman || moreApp {
			continue
		}
		if rolled == nil {
			return nil, false, nil
		}
		// The new file may begin inside a line, and others may have come and
		// gone between the two.
		if err := l.app.close(); err != nil {
			return nil, false, errors.Join(err, rolled.close())
		}
		l.app, l.joiner = rolled, joiner{inside: true}
		rolled, skipped = nil, true
	}
}

// rolled opens the container's log if Podman has started it over: conmon
// renames a new file into its place. It is nil if it hasn't. Podman's own
// log is then still the one open here: a start replaces it before the
// container's (newLogs), so it is looked at after the container's is opened.
func (l *runLog) rolled() (*logFile, error) {
	other, err := l.app.replaced()
	if err != nil || !other {
		return nil, err
	}
	app, err := openLogFile(l.app.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil // a start, or a removal, has begun
	}
	if err != nil {
		return nil, err
	}
	same, err := l.podman.inPlace()
	if err != nil || !same {
		return nil, errors.Join(err, app.close())
	}
	return app, nil
}

// Replaced says whether a start has made new logs: Podman's own is another
// file then. The container's is one also when Podman starts it over.
func (l *runLog) Replaced() (bool, error) { return l.podman.replaced() }

func (l *runLog) Close() error {
	return errors.Join(l.podman.close(), l.app.close())
}

// readPodman reads at most limit bytes of Podman's log, and returns its
// lines, but for empty ones and the container IDs that Podman prints. lost
// says that a line was dropped, or the file started over; more, that
// something was read.
func (l *runLog) readPodman(limit int64) (lines []workload.LogLine, lost, more bool, err error) {
	raw, lost, _, more, err := l.podman.read(limit)
	for _, line := range raw {
		if line != "" && !containerID.MatchString(line) {
			lines = append(lines, workload.LogLine{Podman: true, Text: line})
		}
	}
	return lines, lost, more, err
}

// readApp is readPodman for the container's own log, whose split lines it
// joins. It leaves out a line that isn't of the k8s-file format.
func (l *runLog) readApp(limit int64) (lines []workload.LogLine, lost, more bool, err error) {
	raw, lost, over, more, err := l.app.read(limit)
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
	offset int64  // all before it is read
	head   []byte // the file's first bytes, at most headBytes
	inside bool   // offset is inside a line whose start wasn't read: the rest is dropped
}

func openLogFile(path string) (*logFile, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return &logFile{path: path, file: file}, nil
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

// read reads at most limit bytes, and returns the whole lines in them, with
// no line ending. A line that isn't finished is left for later. over says
// that the file was started over in place, as a smaller size or another
// first line tells, and is read from its start; lost, that it was, or that a
// line longer than limit is dropped; more, that something was read.
func (f *logFile) read(limit int64) (lines []string, lost, over, more bool, err error) {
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
	data, err := f.at(f.offset, min(limit, max(0, info.Size()-f.offset)))
	if err != nil {
		return nil, false, false, false, err
	}
	end := bytes.LastIndexByte(data, '\n') + 1
	switch {
	case end > 0:
		data = data[:end]
	case int64(len(data)) == limit: // none of a line's ends: too long
		lost, f.inside = !f.inside, true
		f.offset += limit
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
