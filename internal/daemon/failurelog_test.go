package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
)

// logLines is a slog.Handler that keeps each record as one line: its level,
// its message, then its attributes as key=value.
type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) Enabled(context.Context, slog.Level) bool { return true }
func (l *logLines) WithAttrs([]slog.Attr) slog.Handler       { panic("logLines: WithAttrs is not used") }
func (l *logLines) WithGroup(string) slog.Handler            { panic("logLines: WithGroup is not used") }

func (l *logLines) Handle(_ context.Context, r slog.Record) error {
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

// take returns the lines logged since the last take.
func (l *logLines) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	lines := l.lines
	l.lines = nil
	return lines
}

func wantLines(t *testing.T, l *logLines, want ...string) {
	t.Helper()
	if got := l.take(); !slices.Equal(got, want) {
		t.Errorf("logged %q, want %q", got, want)
	}
}

func TestFailureLogLogsEachFailureOnceAndTheRecovery(t *testing.T) {
	lines := &logLines{}
	l := newFailureLog[string](slog.New(lines), slog.LevelWarn, "peer")
	down, refused := errors.New("down"), errors.New("refused")

	l.recovered("a", "works again")
	wantLines(t, lines) // a was not failing
	l.failed("a", "fails", down)
	wantLines(t, lines, "WARN fails peer=a err=down")
	l.failed("a", "fails", errors.New("down")) // the same error, as text
	wantLines(t, lines)
	l.failed("b", "fails", down) // each subject on its own
	wantLines(t, lines, "WARN fails peer=b err=down")
	l.failed("a", "fails", refused) // a new error for a
	wantLines(t, lines, "WARN fails peer=a err=refused")
	l.recovered("a", "works again")
	wantLines(t, lines, "INFO works again peer=a")
	l.recovered("a", "works again")
	wantLines(t, lines)
	l.failed("a", "fails", refused) // failing again after the recovery
	wantLines(t, lines, "WARN fails peer=a err=refused")
}

func TestFailureLogOfOneSubjectNamesNone(t *testing.T) {
	lines := &logLines{}
	l := newFailureLog[struct{}](slog.New(lines), slog.LevelError, "")
	l.failed(struct{}{}, "fails", errors.New("down"))
	l.failed(struct{}{}, "fails", errors.New("down"))
	l.recovered(struct{}{}, "works again")
	wantLines(t, lines, "ERROR fails err=down", "INFO works again")
}

// settle takes what it is given as the whole of what fails now.
func TestFailureLogSettle(t *testing.T) {
	lines := &logLines{}
	l := newFailureLog[string](slog.New(lines), slog.LevelError, "key")
	down := errors.New("down")

	l.settle(map[string]error{"a": down}, "fails", "works again")
	wantLines(t, lines, "ERROR fails key=a err=down")
	l.settle(map[string]error{"a": down}, "fails", "works again")
	wantLines(t, lines)
	l.settle(map[string]error{"b": down}, "fails", "works again")
	got := lines.take()
	slices.Sort(got)
	if want := []string{"ERROR fails key=b err=down", "INFO works again key=a"}; !slices.Equal(got, want) {
		t.Errorf("logged %q, want %q", got, want)
	}
	l.settle(nil, "fails", "works again")
	wantLines(t, lines, "INFO works again key=b")
}
