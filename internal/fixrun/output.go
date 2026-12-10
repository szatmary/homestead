package fixrun

import (
	"strings"
	"sync"
)

// tail is a run's output: it keeps the last limit bytes written to it. Its
// commands write it while Latest reads it.
type tail struct {
	limit int

	mu        sync.Mutex
	buf       []byte
	truncated bool // bytes were dropped from the front
	open      bool // the last byte kept does not end a line
	sealed    bool // the run ended: what is written now is dropped
}

// Write keeps p, dropping the oldest bytes past the limit; once the output
// is sealed, it drops all of p. It never fails, so that a writer never
// blocks on a full pipe.
func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.sealed {
		t.keep(p)
	}
	return len(p), nil
}

// line writes s on a line of its own. It first ends the line the output is
// on, if the output does not end with a line break, then writes s and a
// line break.
func (t *tail) line(s string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sealed {
		return
	}
	if t.open {
		t.keep([]byte("\n"))
	}
	t.keep([]byte(s + "\n"))
}

// seal ends the output as its run ends: a process left running cannot
// change an ended run's output.
func (t *tail) seal() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sealed = true
}

// keep appends p, dropping the oldest bytes past the limit. t.mu is held.
func (t *tail) keep(p []byte) {
	if len(p) == 0 {
		return
	}
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.limit; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
		t.truncated = true
	}
	t.open = p[len(p)-1] != '\n'
}

// read returns the output kept, made valid UTF-8: each run of bytes that is
// not, such as the end of a character the limit cut, is U+FFFD. truncated
// is whether bytes were dropped.
func (t *tail) read() (output string, truncated bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.ToValidUTF8(string(t.buf), "\uFFFD"), t.truncated
}
