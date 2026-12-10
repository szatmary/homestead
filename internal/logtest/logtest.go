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
// its message, then its attributes as key=value.
type Lines struct {
	mu    sync.Mutex
	lines []string
}

func (l *Lines) Enabled(context.Context, slog.Level) bool { return true }
func (l *Lines) WithAttrs([]slog.Attr) slog.Handler       { panic("logtest: WithAttrs is not used") }
func (l *Lines) WithGroup(string) slog.Handler            { panic("logtest: WithGroup is not used") }

func (l *Lines) Handle(_ context.Context, r slog.Record) error {
	line := []string{r.Level.String(), r.Message}
	r.Attrs(func(a slog.Attr) bool {
		line = append(line, fmt.Sprintf("%s=%v", a.Key, a.Value))
		return true
	})
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, strings.Join(line, " "))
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
