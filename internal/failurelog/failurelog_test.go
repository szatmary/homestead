package failurelog

import (
	"errors"
	"log/slog"
	"slices"
	"testing"

	"github.com/szatmary/homestead/internal/logtest"
)

func TestLogLogsEachFailureOnceAndTheRecovery(t *testing.T) {
	lines := &logtest.Lines{}
	l := New[string](slog.New(lines), slog.LevelWarn, "peer")
	down, refused := errors.New("down"), errors.New("refused")

	l.Recovered("a", "works again")
	lines.Want(t) // a was not failing
	l.Failed("a", "fails", down)
	lines.Want(t, "WARN fails peer=a err=down")
	l.Failed("a", "fails", errors.New("down")) // the same error, as text
	lines.Want(t)
	l.Failed("b", "fails", down) // each subject on its own
	lines.Want(t, "WARN fails peer=b err=down")
	l.Failed("a", "fails", refused) // a new error for a
	lines.Want(t, "WARN fails peer=a err=refused")
	l.Recovered("a", "works again")
	lines.Want(t, "INFO works again peer=a")
	l.Recovered("a", "works again")
	lines.Want(t)
	l.Failed("a", "fails", refused) // failing again after the recovery
	lines.Want(t, "WARN fails peer=a err=refused")
}

func TestLogOfOneSubjectNamesNone(t *testing.T) {
	lines := &logtest.Lines{}
	l := New[struct{}](slog.New(lines), slog.LevelError, "")
	l.Failed(struct{}{}, "fails", errors.New("down"))
	l.Failed(struct{}{}, "fails", errors.New("down"))
	l.Recovered(struct{}{}, "works again")
	lines.Want(t, "ERROR fails err=down", "INFO works again")
}

// Settle takes what it is given as the whole of what fails now.
func TestLogSettle(t *testing.T) {
	lines := &logtest.Lines{}
	l := New[string](slog.New(lines), slog.LevelError, "key")
	down := errors.New("down")

	l.Settle(map[string]error{"a": down}, "fails", "works again")
	lines.Want(t, "ERROR fails key=a err=down")
	l.Settle(map[string]error{"a": down}, "fails", "works again")
	lines.Want(t)
	l.Settle(map[string]error{"b": down}, "fails", "works again")
	got := lines.Take()
	slices.Sort(got)
	if want := []string{"ERROR fails key=b err=down", "INFO works again key=a"}; !slices.Equal(got, want) {
		t.Errorf("logged %q, want %q", got, want)
	}
	l.Settle(nil, "fails", "works again")
	lines.Want(t, "INFO works again key=b")
}
