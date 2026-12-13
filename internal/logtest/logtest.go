// Package logtest keeps what a test's logger logs, one line a record, for
// the test to compare with what it wants. Only tests import it.
package logtest

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Lines is a slog.Handler that keeps each record as one line: its level,
// its message, then its attributes as key=value, those of the logger first.
type Lines struct {
	mu    sync.Mutex
	lines []string
}

func (l *Lines) Enabled(context.Context, slog.Level) bool { return true }
func (l *Lines) WithAttrs(as []slog.Attr) slog.Handler    { return &withAttrs{lines: l, attrs: as} }
func (l *Lines) WithGroup(string) slog.Handler            { panic("logtest: WithGroup is not used") }

func (l *Lines) Handle(_ context.Context, r slog.Record) error {
	l.keep(nil, r)
	return nil
}

// keep keeps r, with the logger's attributes as.
func (l *Lines) keep(as []slog.Attr, r slog.Record) {
	line := []string{r.Level.String(), r.Message}
	for _, a := range as {
		line = append(line, fmt.Sprintf("%s=%v", a.Key, a.Value))
	}
	r.Attrs(func(a slog.Attr) bool {
		line = append(line, fmt.Sprintf("%s=%v", a.Key, a.Value))
		return true
	})
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, strings.Join(line, " "))
}

// withAttrs is Lines, for a logger with attributes of its own.
type withAttrs struct {
	lines *Lines
	attrs []slog.Attr
}

func (w *withAttrs) Enabled(context.Context, slog.Level) bool { return true }
func (w *withAttrs) WithGroup(string) slog.Handler            { panic("logtest: WithGroup is not used") }

func (w *withAttrs) WithAttrs(as []slog.Attr) slog.Handler {
	return &withAttrs{lines: w.lines, attrs: append(slices.Clone(w.attrs), as...)}
}

func (w *withAttrs) Handle(_ context.Context, r slog.Record) error {
	w.lines.keep(w.attrs, r)
	return nil
}

// Take returns the lines logged since the last Take.
func (l *Lines) Take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	lines := l.lines
	l.lines = nil
	return lines
}

// Want fails the test unless the lines logged since the last Take are want,
// in order. It takes them.
func (l *Lines) Want(t *testing.T, want ...string) {
	t.Helper()
	if got := l.Take(); !slices.Equal(got, want) {
		t.Errorf("logged %q, want %q", got, want)
	}
}
