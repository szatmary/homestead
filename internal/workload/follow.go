package workload

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// LogLine is a line of a container's logs.
type LogLine struct {
	Podman bool      // Podman or the unit's other commands wrote it, not the container
	Time   time.Time // when it was written; zero for Podman's, which have none
	Text   string
}

// LogMark is something that happened between two lines of a container's
// logs.
type LogMark int

const (
	// MarkNone: the entry is a line.
	MarkNone LogMark = iota
	// MarkRestarted: the container was started again.
	MarkRestarted
	// MarkSkipped: lines may be missing, as when Podman starts the
	// container's log over.
	MarkSkipped
	// MarkSecretsUnknown: lines are withheld, since the values they may
	// hold aren't known now.
	MarkSecretsUnknown
)

// LogEntry is a line, or a mark, which has no text.
type LogEntry struct {
	LogLine
	Mark LogMark
}

// LogLimit bounds the lines that one call returns: none of Lines or more,
// nor after Bytes of text, which the last line may go past. The zero value
// is no bound.
type LogLimit struct{ Lines, Bytes int }

// Less is what is left of l after lines of bytes in all; full says that it
// is nothing.
func (l LogLimit) Less(lines, bytes int) (rest LogLimit, full bool) {
	if l == (LogLimit{}) {
		return l, false
	}
	rest = LogLimit{Lines: l.Lines - lines, Bytes: l.Bytes - bytes}
	return rest, rest.Lines <= 0 || rest.Bytes <= 0
}

// LogPosition says how far a RunLog has read, and of which files, in its
// Engine's own form, for Engine.ResumeLog. It holds no text of the logs.
// The zero value is no position.
type LogPosition string

// RunLog reads a container's two log files, those of the run they were
// opened in: Podman's, and the container's own, on through each time Podman
// starts that one over. One goroutine uses it at a time.
type RunLog interface {
	// Read returns the whole lines written since the last Read, Podman's
	// first, as they were written: with the secrets' values, uncut, and not
	// always valid UTF-8. It reads at most 1 MiB at a time, and returns no
	// more than limit, so there may be more: it returns no line, and not
	// skipped, only at the end. skipped says that lines may be missing
	// before these.
	Read(limit LogLimit) (lines []LogLine, skipped bool, err error)
	// KeepUp opens the file that Podman has started the container's log over
	// with, if it has, as Read does, but reads nothing. Called now and then
	// while lines are withheld, it saves the end of a run from a start, which
	// deletes the files: at most two of the container's own are open, the one
	// being read and the newest.
	KeepUp() error
	// Position is where the last Read ended. It is only for a RunLog that
	// began at the logs' start, or at a position.
	Position() LogPosition
	// Replaced says whether a start has given the container new files, which
	// this RunLog doesn't read. Its own are complete then: a start waits
	// until the old run has stopped.
	Replaced() (bool, error)
	Close() error
}

// ErrNotHere is the error for a container that the node's list doesn't
// have.
var ErrNotHere = errors.New("workload: this node runs no such container")

// ErrOtherRun is Engine.ResumeLog's error for a position in the files of a
// run that a start has ended since.
var ErrOtherRun = errors.New("workload: the container was started again since, with new logs")

// maxLogText is the most bytes of text a LogEntry has.
const maxLogText = 4096

// maxPollReads bounds what one Poll reads, of an old run's files and then
// the new one's; the next goes on from there.
const maxPollReads = 3

// MaxPollMarks is more marks than one Poll returns: each read may find lines
// skipped, or open files that are another run's, maybe after lines that were
// lost, and the unit's invocation may be a new one.
const MaxPollMarks = 3*maxPollReads + 1

// Follower follows the logs of a container on this node, through its
// restarts, with the values of its secrets blanked. One goroutine uses it at
// a time.
type Follower struct {
	// Limit bounds what one Poll returns, but for up to MaxPollMarks marks.
	Limit LogLimit

	r    *Reconciler
	name string
	tail int         // the lines to start with, for the next OpenLog
	from LogPosition // where to start instead, if set
	// done is the position after the entries returned, and ended that of the
	// end of the last files closed.
	done, ended LogPosition

	log       RunLog // the files being read; nil until opened, and between two runs
	logRun    uint64 // the run it was opened in, and
	logGiven  uint64 // the id of its logSecrets; once it is closed, still those of the lines held
	unsure    bool   // log, or the lines held, may have a value that no lookup has given: since it was opened, they were read, or a lookup failed
	restarted bool   // the last files were read to their end: new ones are another run's
	lost      bool   // lines of the last files may never have been read

	// held are the entries read and not yet returned, unblanked. No more is
	// read while there are some, as while a lookup fails.
	held []LogEntry
	// blank blanks every value looked up so far, pieces: a run's old files
	// are read on after a start with new values. nil until a lookup worked.
	blank  func([]string) []string
	pieces []string
	looked lookedUp // what pieces were last looked up for

	invocation string // the unit's, as last read; "" if none
	// awaited is whether a start was queued and the unit hasn't begun it:
	// its next invocation is no restart of systemd's own.
	awaited bool
	unknown bool // MarkSecretsUnknown was returned, and no line since
}

// lookedUp is what a lookup of a run's values was for: a run, its secrets,
// and its unit's state after the lines were read. While all of it stays,
// nothing has started that could have been given other values.
type lookedUp struct {
	run         uint64
	uses        []SecretUse
	invocation  string
	active      string
	activeSince time.Time
}

func (l lookedUp) equal(o lookedUp) bool {
	return l.run == o.run && slices.Equal(l.uses, o.uses) && l.invocation == o.invocation &&
		l.active == o.active && l.activeSince.Equal(o.activeSince)
}

// Follow returns a Follower of the logs of the container name, from their
// last tail lines, or from their start if tail is negative. It opens
// nothing: the first Poll does. It is ErrNotHere if the node's list has no
// such container.
func (r *Reconciler) Follow(name string, tail int) (*Follower, error) {
	if !r.logSecrets(name).listed {
		return nil, ErrNotHere
	}
	return &Follower{r: r, name: name, tail: tail}, nil
}

// FollowFrom is Follow from the logs' start, or, if from isn't the zero
// value, from what another Follower of the container had returned when from
// was its Position. If the container has other files by then, it gives
// MarkSkipped, as lines of the old ones may never have been read, and
// MarkRestarted if a start made them.
func (r *Reconciler) FollowFrom(name string, from LogPosition) (*Follower, error) {
	f, err := r.Follow(name, -1)
	if err != nil {
		return nil, err
	}
	f.from, f.done = from, from
	return f, nil
}

// Position is the position after all that Poll has returned, for FollowFrom.
// Lines withheld come after it. It is only for a Follower with no tail.
func (f *Follower) Position() LogPosition { return f.done }

// Close closes the files that are open.
func (f *Follower) Close() error {
	if f.log == nil {
		return nil
	}
	err := f.log.Close()
	f.log = nil
	return err
}

// Poll looks once for what is new, and returns it: nothing, if nothing is.
// A long log may take several. Lines whose values can't be known, since a
// lookup fails, or the secrets changed and the container hasn't been
// restarted, or its log files aren't known to be its own (LogSecrets), are
// withheld, which one MarkSecretsUnknown says: they are read once the values
// are known. It is ErrNotHere once the container has left the node's list.
//
// The values are looked up after the lines are read, and again whenever the
// unit has started since: Podman gets a secret's newest value at each start,
// so a value of the ID the list names is then the one the lines may hold.
func (f *Follower) Poll(ctx context.Context) ([]LogEntry, error) {
	secrets := f.r.logSecrets(f.name)
	switch {
	case !secrets.listed:
		return nil, ErrNotHere
	case !secrets.ok:
		return f.withhold()
	}
	switch {
	case f.logGiven == secrets.id:
	case f.logRun == secrets.run:
		f.logGiven = secrets.id // the list went back to what the files are of
	case f.unsure || f.logGiven != secrets.before:
		// What is held, and the files, if they are open yet, may hold a value
		// that was never looked up, and can't be now, as one that came and
		// went between the two; or they are another container's of the name.
		f.held, f.unsure = nil, false
		if f.log != nil {
			if err := f.endRun(); err != nil {
				return nil, err
			}
		}
	}
	if len(f.held) == 0 {
		ok, err := f.read(secrets)
		if err != nil {
			return nil, err
		}
		if !ok {
			return f.withhold()
		}
	}
	if f.log == nil && len(f.held) == 0 {
		return nil, nil // not started yet
	}
	u, err := f.r.engine.State(ctx, f.name)
	if err != nil {
		return nil, fmt.Errorf("workload: follow the logs of %s: %w", f.name, err)
	}
	if err := f.observe(u); err != nil {
		return nil, err
	}
	if len(f.held) == 0 {
		return nil, nil
	}
	now := lookedUp{run: secrets.run, uses: secrets.uses, invocation: u.InvocationID, active: u.Active, activeSince: u.ActiveSince}
	// While a unit starts, Podman may look up the values at any moment.
	if f.blank == nil || u.Active == "activating" || !f.looked.equal(now) {
		pieces, err := secretPieces(ctx, f.r.values, secrets.uses)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			f.unsure = true // even with only a mark held: log may have more
			return f.withhold()
		}
		f.pieces = append(f.pieces, pieces...)
		slices.Sort(f.pieces)
		f.pieces = slices.Compact(f.pieces)
		f.blank, f.looked = blankPieces(f.pieces), now
	}
	f.unsure = false
	return f.take(), nil
}

// KeepUp is for a caller that has no room for what Poll returns, in place of
// Poll: it reads nothing, but a start then deletes less that is unread
// (RunLog.KeepUp).
func (f *Follower) KeepUp() error {
	if f.log == nil {
		return nil
	}
	if err := f.log.KeepUp(); err != nil {
		return f.failed(err)
	}
	return nil
}

// withhold returns the mark that says lines are withheld, once until one is
// returned. The files are kept up with, so that the lines are still there
// once they can be given.
func (f *Follower) withhold() ([]LogEntry, error) {
	if err := f.KeepUp(); err != nil {
		return nil, err
	}
	if f.unknown {
		return nil, nil
	}
	f.unknown = true
	return []LogEntry{{Mark: MarkSecretsUnknown}}, nil
}

// read reads what is new into held: to the end of an old run's files, then
// the new run's, which it opens. secrets are the container's as the Poll
// began: ok is false if they changed while files were opened, which are then
// left unopened, since it isn't known which of the two the files are of.
func (f *Follower) read(secrets logSecrets) (ok bool, err error) {
	for range maxPollReads {
		if f.log == nil {
			if ok, err := f.open(secrets); err != nil || !ok || f.log == nil {
				return ok, err
			}
		}
		// Asked first: what is read next is then all an ended run wrote.
		replaced, err := f.log.Replaced()
		if err != nil {
			return true, f.failed(err)
		}
		bytes := 0
		for _, e := range f.held {
			bytes += len(e.Text)
		}
		rest, full := f.Limit.Less(len(f.held), bytes)
		if full {
			return true, nil
		}
		lines, skipped, err := f.log.Read(rest)
		if err != nil {
			return true, f.failed(err)
		}
		if skipped {
			f.held = append(f.held, LogEntry{Mark: MarkSkipped})
		}
		for _, line := range lines {
			f.held = append(f.held, LogEntry{LogLine: line})
			f.unsure = true
		}
		switch {
		case !replaced:
			return true, nil
		case len(lines) == 0 && !skipped:
			if err := f.endRun(); err != nil {
				return true, err
			}
		}
	}
	return true, nil
}

// endRun closes the files of a run that a start has ended.
func (f *Follower) endRun() error {
	f.restarted = true
	f.ended = f.log.Position()
	if err := f.Close(); err != nil {
		return f.failed(err)
	}
	return nil
}

// open opens the files of the container's run, whose secrets are secrets,
// if it has any: ok is false if that changed meanwhile.
func (f *Follower) open(secrets logSecrets) (ok bool, err error) {
	var log RunLog
	if f.from != "" {
		log, err = f.r.engine.ResumeLog(f.name, f.from)
		if errors.Is(err, ErrOtherRun) {
			f.from, f.lost, f.restarted = "", true, true
		}
	}
	if f.from == "" {
		log, err = f.r.engine.OpenLog(f.name, f.tail)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil // the container was never started
	}
	if err != nil {
		return true, f.failed(err)
	}
	if now := f.r.logSecrets(f.name); !now.ok || now.id != secrets.id {
		if err := log.Close(); err != nil {
			return true, f.failed(err)
		}
		return false, nil
	}
	f.log, f.logRun, f.logGiven, f.unsure, f.tail, f.from = log, secrets.run, secrets.id, true, -1, ""
	if f.lost {
		f.held, f.lost = append(f.held, LogEntry{Mark: MarkSkipped}), false
	}
	if f.restarted {
		f.held = append(f.held, LogEntry{Mark: MarkRestarted})
		f.restarted, f.awaited = false, true
	}
	return true, nil
}

// observe takes in the state of the unit, u, read after the lines held: a
// new invocation in the same files is systemd's own restart, unless it is
// the start that made them. A unit that has none, as between the two, is
// still of the last. So is one whose files a start has replaced since they
// were read: its invocation is taken in with the new files.
func (f *Follower) observe(u UnitState) error {
	invocation := strings.Trim(u.InvocationID, "0")
	last := f.invocation
	if invocation == "" || invocation == last || f.log == nil {
		return nil
	}
	if replaced, err := f.log.Replaced(); err != nil {
		return f.failed(err)
	} else if replaced {
		return nil
	}
	f.invocation = invocation
	if last == "" {
		// A unit that isn't running, whose logs are new, has a start queued.
		f.awaited = u.Active != "activating" && !isRunning(u.Active)
		return nil
	}
	if !f.awaited {
		f.held = append(f.held, LogEntry{Mark: MarkRestarted})
	}
	f.awaited = false
	return nil
}

// take returns the entries held, blanked whole, then made valid UTF-8 and
// cut to maxLogText.
func (f *Follower) take() []LogEntry {
	entries := f.held
	f.held, f.unknown = nil, false
	f.done = f.ended
	if f.log != nil {
		f.done = f.log.Position()
	}
	texts := make([]string, len(entries))
	for i, e := range entries {
		texts[i] = e.Text
	}
	for i, text := range f.blank(texts) {
		entries[i].Text = cut(strings.ToValidUTF8(text, "\uFFFD"), maxLogText)
	}
	return entries
}

// cut returns at most the first n bytes of s, ending on a character.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.Clone(s[:n]) // not keeping all of s
}

func (f *Follower) failed(err error) error {
	return fmt.Errorf("workload: follow the logs of %s: %w", f.name, err)
}
