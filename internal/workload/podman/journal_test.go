package podman

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

const invocation = "0123456789abcdef0123456789abcdef"

// fakeRun is a command runner that records the command it was given and
// answers with out and err.
type fakeRun struct {
	out string
	err error
	got []string // the command and its arguments
}

func (f *fakeRun) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.got = append([]string{name}, args...)
	return []byte(f.out), f.err
}

func TestJournalArgs(t *testing.T) {
	f := &fakeRun{out: "boom\n"}
	if _, err := failedRun(t.Context(), f.run, invocation); err != nil {
		t.Fatal(err)
	}
	want := []string{"journalctl", "_SYSTEMD_INVOCATION_ID=" + invocation, "-o", "cat", "--no-pager", "-n", "10"}
	if !slices.Equal(f.got, want) {
		t.Errorf("ran %q, want %q", f.got, want)
	}
}

// The journal is run only for an invocation ID that is 32 lowercase hex
// digits: anything else is no ID systemd gave.
func TestJournalRefusesABadInvocation(t *testing.T) {
	for _, id := range []string{"", "abc", strings.ToUpper(invocation), invocation + "0", "g123456789abcdef0123456789abcdef"} {
		f := &fakeRun{}
		if _, err := failedRun(t.Context(), f.run, id); err == nil {
			t.Errorf("invocation %q: no error", id)
		}
		if f.got != nil {
			t.Errorf("invocation %q: ran %q", id, f.got)
		}
	}
}

func lines(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("line %02d", i+1)
	}
	return out
}

func TestJournalLimits(t *testing.T) {
	t.Run("the last 10 lines", func(t *testing.T) {
		f := &fakeRun{out: strings.Join(lines(15), "\n") + "\n"}
		got, err := failedRun(t.Context(), f.run, invocation)
		if err != nil {
			t.Fatal(err)
		}
		if want := lines(15)[5:]; !slices.Equal(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	t.Run("2 KiB, the oldest lines first", func(t *testing.T) {
		var in []string
		for i := range 6 { // 6 lines of 512 bytes: 3 KiB
			in = append(in, strings.Repeat(string(rune('a'+i)), 512))
		}
		f := &fakeRun{out: strings.Join(in, "\n") + "\n"}
		got, err := failedRun(t.Context(), f.run, invocation)
		if err != nil {
			t.Fatal(err)
		}
		if size := len(strings.Join(got, "\n")); size > 2048 {
			t.Errorf("%d bytes, want at most 2048", size)
		}
		if want := in[3:]; len(got) != 3 || !slices.Equal(got, want) {
			t.Errorf("kept %d lines, want the newest 3 whole", len(got))
		}
	})
	t.Run("a last line over 2 KiB keeps its end", func(t *testing.T) {
		long := strings.Repeat("x", 3000) + "END"
		f := &fakeRun{out: "first\n" + long + "\n"}
		got, err := failedRun(t.Context(), f.run, invocation)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || len(got[0]) != 2048 || !strings.HasSuffix(got[0], "END") {
			t.Errorf("got %d lines, first %d bytes", len(got), len(got[0]))
		}
	})
}

func TestJournalNoLines(t *testing.T) {
	f := &fakeRun{out: "\n"}
	if _, err := failedRun(t.Context(), f.run, invocation); err == nil || !strings.Contains(err.Error(), invocation) {
		t.Errorf("err = %v, want one naming the invocation", err)
	}
}

func TestJournalUnreadable(t *testing.T) {
	cause := errors.New("exit status 1: no journal files")
	f := &fakeRun{err: cause}
	_, err := failedRun(t.Context(), f.run, invocation)
	if !errors.Is(err, cause) {
		t.Fatalf("err = %v, want one wrapping %v", err, cause)
	}
	for _, want := range []string{"journalctl", invocation} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want it to name %q", err, want)
		}
	}
}
