// Package logfile is the daemon's log on macOS (spec §5): a file that the
// daemon writes, and rotates by size itself, so that the log stays bounded
// however long the daemon runs. launchd opens a daemon's output file once,
// as it starts the daemon, so a rotation from outside the daemon could not
// bound it. On Linux the daemon logs to stderr, and the journal keeps and
// rotates its log.
package logfile

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sync"
)

// Limit is the size past which the daemon's log is rotated: the log and its
// one old file hold at most about twice it.
const Limit = 10 << 20 // 10 MiB

// File is a log at a path that a write first rotates, if the write would
// take the log past its limit: the log is renamed to <path>.1, replacing
// the old file there, and a new log is started at path. Each Write goes
// whole to one file, so a logger that writes each record in one call, as
// slog's handlers do, never splits a record between the two. A File is safe
// for concurrent use.
type File struct {
	path     string
	limit    int64
	failures io.Writer

	mu sync.Mutex
	f  *os.File
	// written counts the bytes in f since it was opened, or since a
	// rotation of it last failed.
	written int64
}

// Open opens the log at path, appending to what it holds, to be rotated at
// limit bytes. A log that holds limit bytes already is rotated now. Either
// failing is an error that names the path. A rotation that fails later is
// reported to failures (Write).
func Open(path string, limit int64, failures io.Writer) (*File, error) {
	f, err := openFile(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("logfile: %w", err), f.Close())
	}
	l := &File{path: path, limit: limit, failures: failures, f: f, written: info.Size()}
	if l.written >= limit {
		if err := l.rotate(); err != nil {
			return nil, errors.Join(err, l.f.Close())
		}
	}
	return l, nil
}

// Write writes p to the log, which it rotates first if p would take the
// log past its limit. An empty log is not rotated, so a p longer than the
// limit is written whole, to a file of its own.
//
// A rotation that fails is reported to failures, naming the path, and p is
// written to the file the log has, so that no record is lost. The rotation
// is tried again once another limit's worth is written: a failure that
// lasts is reported once for each limit's worth, not for each record.
func (l *File) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.written > 0 && l.written+int64(len(p)) > l.limit {
		if err := l.rotate(); err != nil {
			fmt.Fprintf(l.failures, "%v: the log goes on in the file it has, and is rotated again after another %d bytes\n", err, l.limit)
			l.written = 0
		}
	}
	n, err := l.f.Write(p)
	l.written += int64(n)
	return n, err
}

// Close closes the log.
func (l *File) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f.Close()
}

// rotate renames the log to <path>.1, replacing any file there, and starts
// a new log at path. A log that is no longer at path leaves nothing to
// rename, and a new log is started: one the owner removed, or one that a
// rotation renamed before it failed to start the new log.
func (l *File) rotate() error {
	old := l.path + ".1"
	if err := os.Rename(l.path, old); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("logfile: rotate the log: %w", err)
	}
	f, err := openFile(l.path)
	if err != nil {
		return err
	}
	err = l.f.Close()
	l.f, l.written = f, 0
	if err != nil {
		return fmt.Errorf("logfile: close the rotated log %s: %w", old, err)
	}
	return nil
}

// openFile opens the log at path to append to it, and creates it if it is
// missing, mode 0600: the log holds what the daemon logs, and only the
// daemon's account, which owns it, may read it.
func openFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("logfile: open the log: %w", err)
	}
	return f, nil
}
