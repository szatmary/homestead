package podman

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// journalRecords is how many of a run's last records are read. Podman's
	// event records, about 6 a run, are among them and are left out after the
	// read; the limit keeps a long run's journal from being read whole.
	journalRecords = 100
	// journalLines is how many of a run's last lines are kept.
	journalLines = 10
	// journalBytes is the most the lines may be in all, joined by newlines.
	journalBytes = 2048
)

// runner runs a command and returns what it wrote to standard output. The
// engine's is injected, so tests need no journalctl.
type runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// invocationID is what systemd's InvocationID is, hex-encoded.
var invocationID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// podmanEvents is the SYSLOG_IDENTIFIER of Podman's event records ("container
// create", "container died", ...): they say what Podman did, not why the run
// failed. Podman's own messages under the unit's name are not these.
const podmanEvents = "podman"

// journalArgs returns the arguments of journalctl for the run with the
// invocation ID: its last journalRecords records, as JSON with only the fields
// read. --all gives a large MESSAGE instead of null.
func journalArgs(invocation string) []string {
	return []string{"_SYSTEMD_INVOCATION_ID=" + invocation, "-n", strconv.Itoa(journalRecords), "-o", "json", "--output-fields=MESSAGE,SYSLOG_IDENTIFIER", "--all", "--no-pager"}
}

// journalRecord is the part of one journalctl JSON record that is read. MESSAGE is a
// string, or an array of byte values when it is not valid UTF-8.
type journalRecord struct {
	Identifier string          `json:"SYSLOG_IDENTIFIER"`
	Message    json.RawMessage `json:"MESSAGE"`
}

// text returns the message of the record.
func (r journalRecord) text() (string, error) {
	var err error
	switch {
	case bytes.HasPrefix(r.Message, []byte(`"`)):
		var s string
		err = json.Unmarshal(r.Message, &s)
		return s, err
	case bytes.HasPrefix(r.Message, []byte("[")):
		var b []byte
		err = json.Unmarshal(r.Message, &b)
		return string(b), err
	}
	return "", fmt.Errorf("MESSAGE is neither a string nor an array of bytes: %.40q", r.Message)
}

// failedRun reads what the run of a unit with the invocation ID wrote to the
// journal, apart from Podman's event records: its last lines, at most
// journalLines of them and journalBytes bytes in all, the oldest dropped first
// (spec §5.11).
func failedRun(ctx context.Context, run runner, invocation string) ([]string, error) {
	if !invocationID.MatchString(invocation) {
		return nil, fmt.Errorf("read the journal of invocation %q: not 32 lowercase hex digits", invocation)
	}
	out, err := run(ctx, "journalctl", journalArgs(invocation)...)
	if err != nil {
		return nil, fmt.Errorf("run journalctl for invocation %s: %w", invocation, err)
	}
	var lines []string
	for n, raw := range bytes.Split(out, []byte("\n")) {
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var r journalRecord
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, fmt.Errorf("read journalctl output for invocation %s: line %d is not a record: %w", invocation, n+1, err)
		}
		if r.Identifier == podmanEvents {
			continue
		}
		msg, err := r.text()
		if err != nil {
			return nil, fmt.Errorf("read journalctl output for invocation %s: line %d: %w", invocation, n+1, err)
		}
		// The detail is a protobuf string, which must be valid UTF-8; a
		// message that is not (journalctl gives those as byte arrays) has each
		// bad sequence replaced by U+FFFD.
		msg = strings.ToValidUTF8(msg, "\uFFFD")
		if msg = strings.TrimRight(msg, "\n"); msg != "" {
			lines = append(lines, strings.Split(msg, "\n")...)
		}
	}
	if len(lines) == 0 {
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
