package podman

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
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
	f := &fakeRun{out: record("homestead-x", "boom\n")}
	if _, err := failedRun(t.Context(), f.run, invocation); err != nil {
		t.Fatal(err)
	}
	want := []string{"journalctl", "_SYSTEMD_INVOCATION_ID=" + invocation, "-n", "100", "-o", "json", "--output-fields=MESSAGE,SYSLOG_IDENTIFIER", "--all", "--no-pager"}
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

// record is one line of journalctl's JSON output.
func record(identifier, message string) string {
	return fmt.Sprintf("{\"SYSLOG_IDENTIFIER\":%q,\"MESSAGE\":%q}\n", identifier, message)
}

// records is the output for each message written by the program.
func records(messages ...string) string {
	var out strings.Builder
	for _, m := range messages {
		out.WriteString(record("conmon", m))
	}
	return out.String()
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
		f := &fakeRun{out: records(lines(15)...)}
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
		f := &fakeRun{out: records(in...)}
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
		f := &fakeRun{out: records("first\n", long+"\n")}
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
	f := &fakeRun{out: records("\n", "")}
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

// A real run's records on Podman 4.9.3: its event records come first and last,
// the program's lines between them.
func TestJournalDropsPodmanEvents(t *testing.T) {
	const id = "c3efe35f0a1b"
	f := &fakeRun{out: record("podman", "2026-12-10 15:56:59.93 -0800 PST m=+0.03 container create "+id) +
		record("podman", "2026-12-10 15:56:59.94 -0800 PST m=+0.04 image pull ad4f docker.io/library/busybox:1.37") +
		record("podman", "2026-12-10 15:56:59.95 -0800 PST m=+0.05 container init "+id) +
		record("podman", "2026-12-10 15:56:59.96 -0800 PST m=+0.06 container start "+id) +
		record("systemd-homestead-failing", "reading the settings\n") +
		record("systemd-homestead-failing", "no settings file at /etc/p10/settings.conf\n") +
		record("homestead-failing", id+"\n") +
		record("podman", "2026-12-10 15:57:00.01 -0800 PST m=+0.11 container died "+id) +
		record("podman", "2026-12-10 15:57:00.02 -0800 PST m=+0.12 container remove "+id)}
	got, err := failedRun(t.Context(), f.run, invocation)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"reading the settings", "no settings file at /etc/p10/settings.conf", id}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Podman's own errors, written under the unit's name, say why a start failed.
func TestJournalKeepsPodmansOwnErrors(t *testing.T) {
	msg := "Error: rootlessport listen tcp 0.0.0.0:8080: bind: address already in use"
	f := &fakeRun{out: record("homestead-web", msg+"\n")}
	got, err := failedRun(t.Context(), f.run, invocation)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{msg}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A message that is not valid UTF-8 comes as an array of byte values.
func TestJournalMessageBytes(t *testing.T) {
	f := &fakeRun{out: `{"SYSLOG_IDENTIFIER":"conmon","MESSAGE":[104,105,255,10]}` + "\n"}
	got, err := failedRun(t.Context(), f.run, invocation)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"hi\uFFFD"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// The lines become a protobuf string, so they are valid UTF-8, also when a cut
// at 2 KiB falls inside a character.
func TestJournalLinesAreValidUTF8(t *testing.T) {
	for _, char := range []string{"é", "日本", "😀"} {
		f := &fakeRun{out: records("first\n", strings.Repeat(char, 2048))}
		got, err := failedRun(t.Context(), f.run, invocation)
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(got, "\n")
		if !utf8.ValidString(joined) || len(joined) > 2048 || len(joined) < 2048-utf8.UTFMax {
			t.Errorf("%q: %d bytes, valid = %v, want valid and just under 2048", char, len(joined), utf8.ValidString(joined))
		}
	}
}

// A message of several lines counts as several lines.
func TestJournalSplitsAMessageIntoLines(t *testing.T) {
	f := &fakeRun{out: records("one\ntwo\n\n")}
	got, err := failedRun(t.Context(), f.run, invocation)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"one", "two"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A record that cannot be read is an error naming its line, not skipped.
func TestJournalUnreadableRecord(t *testing.T) {
	for name, bad := range map[string]string{
		"not JSON":     "this is not json",
		"null message": `{"SYSLOG_IDENTIFIER":"conmon","MESSAGE":null}`,
		"no message":   `{"SYSLOG_IDENTIFIER":"conmon"}`,
		"number":       `{"SYSLOG_IDENTIFIER":"conmon","MESSAGE":7}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeRun{out: records("fine\n") + bad + "\n"}
			_, err := failedRun(t.Context(), f.run, invocation)
			if err == nil || !strings.Contains(err.Error(), "line 2") {
				t.Errorf("err = %v, want one naming line 2", err)
			}
		})
	}
}
