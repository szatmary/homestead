// Package failurelog logs the failures of work that is tried again and
// again, one subject at a time: a failure when it starts or its error
// changes, and its recovery, but never the same failure twice in a row.
// Work retried every interval would otherwise fill the log with a line per
// try.
package failurelog

import (
	"context"
	"log/slog"
	"sync"
)

// Log logs the failures of one piece of work, by subject. It is safe to use
// from several goroutines at once.
type Log[K comparable] struct {
	log   *slog.Logger
	level slog.Level // of a failure; a recovery is logged at Info
	attr  string     // the attribute that names the subject; "" for work with one subject

	mu      sync.Mutex
	failing map[K]string // by subject: the error last logged
}

// New returns a Log that logs to log, a failure at level, and names the
// subject of each line with the attribute attr; "" names none, for work
// with one subject.
func New[K comparable](log *slog.Logger, level slog.Level, attr string) *Log[K] {
	return &Log[K]{log: log, level: level, attr: attr, failing: map[K]string{}}
}

// Failed logs msg and err for subject, unless err says what was last logged
// for it.
func (l *Log[K]) Failed(subject K, msg string, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failedLocked(subject, msg, err)
}

// Recovered logs msg for subject, if it was failing.
func (l *Log[K]) Recovered(subject K, msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recoveredLocked(subject, msg)
}

// Settle takes failing as the whole of what fails now: it logs each of its
// failures as Failed does, with failMsg, and the recovery, with recoverMsg,
// of every subject that was failing and is not in failing.
func (l *Log[K]) Settle(failing map[K]error, failMsg, recoverMsg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for subject := range l.failing {
		if _, ok := failing[subject]; !ok {
			l.recoveredLocked(subject, recoverMsg)
		}
	}
	for subject, err := range failing {
		l.failedLocked(subject, failMsg, err)
	}
}

func (l *Log[K]) failedLocked(subject K, msg string, err error) {
	if last, ok := l.failing[subject]; ok && last == err.Error() {
		return
	}
	l.failing[subject] = err.Error()
	l.log.Log(context.Background(), l.level, msg, l.args(subject, "err", err)...)
}

func (l *Log[K]) recoveredLocked(subject K, msg string) {
	if _, ok := l.failing[subject]; !ok {
		return
	}
	delete(l.failing, subject)
	l.log.Info(msg, l.args(subject)...)
}

// args returns the log attributes of a line about subject, then more.
func (l *Log[K]) args(subject K, more ...any) []any {
	if l.attr == "" {
		return more
	}
	return append([]any{l.attr, subject}, more...)
}
