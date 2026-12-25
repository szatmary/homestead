package podman

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/szatmary/homestead/internal/workload"
)

const (
	// failedLines is how many of a run's last lines are kept.
	failedLines = 10
	// failedBytes is the most the lines may be in all, joined by newlines.
	failedBytes = 2048
	// readWindow is how much of the end of a log is read: the last lines are
	// in it, and a log that its writer caps at a megabyte is read whole.
	readWindow = 1 << 20

	// The exit statuses podman gives for its own failures (podman-run(1)):
	// 125 podman itself failed, as in a pull or a bad option; 126 the command
	// in the container could not be run; 127 it was not found. The reason is
	// in the run log.
	podmanFailed   = 125
	cannotRun      = 126
	commandMissing = 127
)

// containerID is a line that is only a container ID, which podman prints on a
// start and which says nothing of why a run failed.
var containerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// failedRun says why run, the last of the container name, failed, by what the
// logs in dir hold (spec §5.11). If its main process did not start, as when
// an ExecStartPre= failed, or ended with status 125, 126 or 127, which podman
// gives for its own failures, the last lines of the run log, which holds what
// the unit's commands and podman wrote; otherwise "exit status N" and the last
// lines of the container's own k8s-file log. At most failedLines lines and
// failedBytes bytes of them, the oldest dropped first. A log with no line
// left gives "did not start" or "exit status N" alone; one that cannot be
// read is an error.
func failedRun(dir, name string, run workload.UnitState) ([]string, error) {
	status := fmt.Sprintf("exit status %d", run.ExitStatus)
	switch {
	case !run.MainStarted:
		return runLogLines(dir, name, "did not start")
	case run.ExitStatus == podmanFailed, run.ExitStatus == cannotRun, run.ExitStatus == commandMissing:
		return runLogLines(dir, name, status)
	}
	lines, err := lastLines(containerLogPath(dir, name), k8sText)
	if err != nil {
		return nil, err
	}
	return append([]string{status}, limit(lines)...), nil
}

// runLogLines returns the last lines of the run log of the container name in
// dir, as failedRun limits them, or none alone if it has no line.
func runLogLines(dir, name, none string) ([]string, error) {
	lines, err := lastLines(runLogPath(dir, name), func(line string) (string, bool, error) {
		return line, !containerID.MatchString(line), nil
	})
	switch {
	case err != nil:
		return nil, err
	case len(lines) == 0:
		return []string{none}, nil
	}
	return limit(lines), nil
}

// errNotK8sLine is the error of a line that is not one of a k8s-file log. It
// never holds the line, which is the container's own output and may hold a
// secret's value: the error shows unblanked where a failure report shows
// (lastLines names the line by its number).
var errNotK8sLine = errors.New("not a k8s-file log line (time, stream, F or P, text)")

// k8sText is the text of a line of a k8s-file log: "<time> <stream> <F|P>
// <text>". A line that is not one is errNotK8sLine.
func k8sText(line string) (string, bool, error) {
	f, ok := k8sFields(line)
	if !ok {
		return "", false, errNotK8sLine
	}
	return f[3], true, nil
}

// k8sFields returns the time, stream, F or P, and text of a line of a
// k8s-file log; ok is false for a line that is not one.
func k8sFields(line string) (f []string, ok bool) {
	f = strings.SplitN(line, " ", 4)
	return f, len(f) == 4 && (f[2] == "F" || f[2] == "P")
}

// lastLines reads the end of the file at path, and returns the last
// failedLines lines that keep accepts, as it gives them, never an empty one.
// It is an error if keep fails on a line, which the error names by its number
// in what was read. No such line is no error: the result is empty.
func lastLines(path string, keep func(line string) (text string, ok bool, err error)) ([]string, error) {
	data, partial, err := readEnd(path)
	if err != nil {
		return nil, err
	}
	all := strings.Split(string(data), "\n")
	first := 0
	if partial {
		first = 1 // the window began inside a line
	}
	var lines []string
	for i := first; i < len(all); i++ {
		raw := strings.TrimSuffix(all[i], "\r")
		if raw == "" {
			continue
		}
		text, ok, err := keep(raw)
		if err != nil {
			return nil, fmt.Errorf("read %s: line %d: %w", path, i+1, err)
		}
		// A message that is not valid UTF-8 has each bad sequence replaced
		// by U+FFFD: the detail is a protobuf string.
		if text = strings.ToValidUTF8(text, "\uFFFD"); ok && text != "" {
			lines = append(lines, text)
		}
	}
	return lines[max(0, len(lines)-failedLines):], nil
}

// readEnd reads the last readWindow bytes of the file at path; partial says
// the file is longer, so that the first line is not whole. Its errors are the
// file's, which name the path.
func readEnd(path string) (data []byte, partial bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if info.Size() > readWindow {
		partial = true
		if _, err := f.Seek(-readWindow, io.SeekEnd); err != nil {
			return nil, false, err
		}
	}
	if data, err = io.ReadAll(f); err != nil {
		return nil, false, err
	}
	return bytes.TrimRight(data, "\n"), partial, nil
}

// limit keeps as many of the last lines from the end as fit in failedBytes,
// joined by newlines. A last line that is longer by itself keeps its end.
func limit(lines []string) []string {
	size := 0
	for i := len(lines) - 1; i >= 0; i-- {
		size += len(lines[i])
		if i < len(lines)-1 {
			size++ // the newline after it
		}
		if size > failedBytes {
			if i == len(lines)-1 {
				return []string{tail(lines[i], failedBytes)}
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
