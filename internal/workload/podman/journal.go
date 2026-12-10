package podman

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// journalLines is how many of a run's last lines are read.
	journalLines = 10
	// journalBytes is the most the lines may be in all, joined by newlines.
	journalBytes = 2048
)

// runner runs a command and returns what it wrote to standard output. The
// engine's is injected, so tests need no journalctl.
type runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// invocationID is what systemd's InvocationID is, hex-encoded.
var invocationID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// journalArgs returns the arguments of journalctl for the run with the
// invocation ID: message text only, the last journalLines lines.
func journalArgs(invocation string) []string {
	return []string{"_SYSTEMD_INVOCATION_ID=" + invocation, "-o", "cat", "--no-pager", "-n", strconv.Itoa(journalLines)}
}

// failedRun reads what the run of a unit with the invocation ID wrote to the
// journal: its last lines, at most journalLines of them and journalBytes
// bytes in all, the oldest dropped first (spec §5.11).
func failedRun(ctx context.Context, run runner, invocation string) ([]string, error) {
	if !invocationID.MatchString(invocation) {
		return nil, fmt.Errorf("read the journal of invocation %q: not 32 lowercase hex digits", invocation)
	}
	out, err := run(ctx, "journalctl", journalArgs(invocation)...)
	if err != nil {
		return nil, fmt.Errorf("run journalctl for invocation %s: %w", invocation, err)
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil, fmt.Errorf("journalctl has no lines for invocation %s", invocation)
	}
	return limit(lines), nil
}

// limit keeps the last journalLines of lines, and as many of those from the
// end as fit in journalBytes, joined by newlines. A last line that is longer
// by itself keeps its end.
func limit(lines []string) []string {
	lines = lines[max(0, len(lines)-journalLines):]
	size := 0
	for i := len(lines) - 1; i >= 0; i-- {
		size += len(lines[i])
		if i < len(lines)-1 {
			size++ // the newline after it
		}
		if size > journalBytes {
			if i == len(lines)-1 {
				return []string{tail(lines[i], journalBytes)}
			}
			return lines[i+1:]
		}
	}
	return lines
}

// tail returns the last n bytes of s, starting on a character.
func tail(s string, n int) string {
	s = s[len(s)-n:]
	for !utf8.RuneStart(s[0]) {
		s = s[1:]
	}
	return s
}
