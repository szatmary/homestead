package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode"

	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/rootfix"
	"github.com/szatmary/homestead/internal/service"
)

// Root's jobs on this node: the fix helper, homestead-fix, does them, as
// `sudo homestead fix --yes` does (cmd/homestead-fix), and the daemon runs
// it on its own (runFixes), once per distinct state of those jobs
// (fixState), one run at a time. The state is the failures whose fix is
// doctor.FixCommand, each by its check's name and what it found, and the
// inputs of root's jobs here: the folders of this node's writable shares,
// the ports below 1024 its containers publish, and its device shares, so
// that a share deleted, made read-only or moved starts a run, which takes
// back what is no longer needed, though no check fails. Until the Doctor
// has run, and the node has its lists of shares and of containers, the
// state isn't known, and nothing runs.
//
// The first state the daemon knows starts a run. After that, a state
// starts no run if the last run was for it: a failed run isn't tried
// again until the state changes, or the daemon starts again. Nor does a
// state with no failure whose inputs are the last run's: the failures are
// gone, and nothing was removed since. Once a run ends, the checks run
// again (checkAgain).
//
// The daemon waits for a run, and never kills it: a process without root
// can't signal one that is root, and the helper ends itself at its own
// time limit, 10 minutes. None runs while a release is installed, by the same
// helper (updates.go). A run that fails puts a few words from the
// helper's last line after what each failure it was for found (annotate),
// whose row still offers `sudo homestead fix`; or, for a run that was for
// no failure, as one that only took back what a deleted share had, on a
// row of their own, rootFixesCheck. The words go once none of the
// failures the run was for fails any more, or the next run ends. The last
// fixOutputLimit bytes of its output go to the daemon's log.

// fixOutputLimit is how much of a run's output the log gets: its last
// bytes, which end with why it failed.
const fixOutputLimit = 64 << 10

// fixWordsLimit is how many characters of the helper's last line a row
// gets.
const fixWordsLimit = 80

// rootFixesCheck is the row of a failed run that was for no failure.
const rootFixesCheck = "Root fixes"

// The failures of a run with no helper to run, which the rows show.
var (
	errHelperMissing   = errors.New("homestead-fix missing: " + doctor.InstallCommand)
	errHelperNotSetuid = errors.New("homestead-fix not setuid: " + doctor.InstallCommand)
)

// failure is a check that fails with the fix doctor.FixCommand: its name,
// and what it found.
type failure struct{ name, found string }

// fixState is what a run of the fix helper is for: the failures, sorted,
// and the inputs, in lines.
type fixState struct {
	failures []failure
	inputs   string
}

func (s fixState) equal(o fixState) bool {
	return slices.Equal(s.failures, o.failures) && s.inputs == o.inputs
}

// fixStateOf returns the state of root's jobs on a node from its checks, the
// shares whose folders are on it, the ports its containers publish, and
// its device shares.
func fixStateOf(checks []doctor.Check, shares []records.Share, ports []uint16, devs []devices.Share) fixState {
	var s fixState
	for _, c := range checks {
		if !c.OK && !c.Note && c.Fix == doctor.FixCommand {
			s.failures = append(s.failures, failure{c.Name, c.Found})
		}
	}
	slices.SortFunc(s.failures, func(a, b failure) int { return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.found, b.found)) })
	s.failures = slices.Compact(s.failures)
	var lines []string
	for _, sh := range shares {
		if !sh.GetReadOnly() {
			lines = append(lines, "folder "+sh.GetPath())
		}
	}
	for _, p := range ports {
		if p <= rootfix.LastPrivilegedPort {
			lines = append(lines, "port "+strconv.Itoa(int(p)))
		}
	}
	for _, d := range devs {
		lines = append(lines, fmt.Sprintf("device %+v", d))
	}
	slices.Sort(lines)
	s.inputs = strings.Join(slices.Compact(lines), "\n")
	return s
}

// helperSlot is the one place of a run of the fix helper on this node, which
// root's jobs and the installs of releases (updates.go) share: the helper does
// one or the other, by what is staged as it runs.
type helperSlot chan struct{}

// tryTake takes the slot if it is free.
func (s helperSlot) tryTake() bool {
	select {
	case s <- struct{}{}:
		return true
	default:
		return false
	}
}

// take takes the slot once it is free; false if ctx ends first.
func (s helperSlot) take(ctx context.Context) bool {
	select {
	case s <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s helperSlot) free() { <-s }

// rootFixes is the runs of the fix helper for root's jobs on this node.
type rootFixes struct {
	run  func() ([]byte, error) // runs the helper: Config.FixHelper
	log  *slog.Logger
	slot helperSlot

	mu     sync.Mutex
	ran    bool      // a run started since the daemon did
	last   fixState  // what the last run was for
	failed []failure // the failures the last run was for, if it failed
	words  string    // what it failed with, in a few words, until none of failed fails, if it was for some
}

func newRootFixes(run func() ([]byte, error), log *slog.Logger) *rootFixes {
	return &rootFixes{run: run, log: log, slot: make(helperSlot, 1)}
}

// start starts a run for state, unless the helper runs, or state is not due: the
// first state, a state whose failures aren't the last run's and are some,
// or whose inputs aren't the last run's. Once the run ends, it calls
// after. It returns a channel that closes once after returns; nil if no
// run started. First, if the last run failed for failures none of which
// is in state, it lets go of what that run failed with, and of the
// failures it was for, which start a run again if they come back.
func (f *rootFixes) start(state fixState, after func()) <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.failed) > 0 && !slices.ContainsFunc(f.failed, func(c failure) bool { return slices.Contains(state.failures, c) }) {
		f.failed, f.words, f.last.failures = nil, "", nil
	}
	due := !f.ran || !state.equal(f.last) && (len(state.failures) > 0 || state.inputs != f.last.inputs)
	if !due || !f.slot.tryTake() {
		return nil
	}
	f.ran, f.last = true, state
	done := make(chan struct{})
	go func() {
		defer close(done)
		out, err := f.run()
		f.finish(state, out, err)
		f.slot.free()
		after()
	}()
	return done
}

// finish takes in the end of the run for state: its output out, and its
// failure err, whose words the rows of its failures show until the next
// run ends.
func (f *rootFixes) finish(state fixState, out []byte, err error) {
	var words string
	if err != nil {
		words = fixWords(out, err)
	}
	f.mu.Lock()
	f.failed, f.words = nil, words
	if err != nil {
		f.failed = state.failures
	}
	f.mu.Unlock()
	if err != nil {
		f.log.Warn("daemon: the fix helper failed", "why", words, "output", string(out))
		return
	}
	f.log.Info("daemon: the fix helper ran", "output", string(out))
}

// annotate returns checks with what the last run failed with, if it did,
// after what each failure it was for found; or, if it was for none, on a
// row of its own, rootFixesCheck, which offers doctor.FixCommand, and
// holds back no container.
func (f *rootFixes) annotate(checks []doctor.Check) []doctor.Check {
	f.mu.Lock()
	failed, words := f.failed, f.words
	f.mu.Unlock()
	if words == "" {
		return checks
	}
	out := slices.Clone(checks)
	if len(failed) == 0 {
		return append(out, doctor.Check{Name: rootFixesCheck, Found: words, Fix: doctor.FixCommand, Contained: true})
	}
	for i, c := range out {
		if !c.OK && !c.Note && c.Fix == doctor.FixCommand && slices.Contains(failed, failure{c.Name, c.Found}) {
			out[i].Found += ": " + words
		}
	}
	return out
}

// fixWords is what a failed run of the fix helper failed with, in a few
// words: the helper's last line, without its name; or, with no output, err,
// as for a helper missing or not setuid (runHelperAt). A control
// character is left out, and a line longer than fixWordsLimit is cut.
func fixWords(out []byte, err error) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	line := strings.TrimSpace(lines[len(lines)-1])
	if line == "" {
		line = err.Error()
	}
	line = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimPrefix(line, "homestead-fix: "))
	if r := []rune(line); len(r) > fixWordsLimit {
		line = string(r[:fixWordsLimit-1]) + "…"
	}
	return line
}

// RunFixHelper is Config.FixHelper: it runs the fix helper at
// service.HelperPath (runHelperAt).
func RunFixHelper() ([]byte, error) { return runHelperAt(service.HelperPath) }

// runHelperAt runs the fix helper at path, with no argument, nothing on
// its stdin, in /, with an empty environment, which it replaces anyway,
// and waits for it: it is never killed, and ends itself at its own time
// limit. It returns the last fixOutputLimit bytes of its output, stdout
// and stderr together, and its failure: errHelperMissing if there is no
// file at path, errHelperNotSetuid if it isn't root's and setuid, which
// install makes it.
func runHelperAt(path string) ([]byte, error) {
	st, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, errHelperMissing
	case err != nil:
		return nil, err
	}
	if st.Sys().(*syscall.Stat_t).Uid != 0 || st.Mode()&fs.ModeSetuid == 0 {
		return nil, errHelperNotSetuid
	}
	out := &tail{limit: fixOutputLimit}
	cmd := exec.Command(path)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = "/", []string{}, out, out
	err = cmd.Run()
	return out.bytes(), err
}

// tail keeps the last limit bytes written to it.
type tail struct {
	limit int
	b     []byte
	cut   bool // whether it let go of any
}

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.limit {
		t.b, t.cut = append([]byte(nil), t.b[len(t.b)-t.limit:]...), true
	}
	return len(p), nil
}

// bytes is what t kept, after "…" and a line's end if it let go of any.
func (t *tail) bytes() []byte {
	if t.cut {
		return append([]byte("…\n"), t.b...)
	}
	return t.b
}

// runFixes starts a run of the fix helper whenever the state of root's
// jobs on this node is known and due (rootFixes.start), once a heartbeat,
// until ctx ends. A run outlives ctx: it is never killed, and the next
// run of this node's tasks starts none until it ends.
func (c *Core) runFixes(ctx context.Context) error {
	tick := c.cfg.Clock.NewTicker(membership.Interval)
	defer tick.Stop()
	for {
		if state, known := c.fixState(); known {
			c.fixes.start(state, c.checkAgain)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C():
		}
	}
}

// fixState returns the state of root's jobs on this node (fixStateOf), from
// its latest checks, with the Network folders check, its shares, and the
// ports and device shares of its containers; and whether it is known: once
// the Doctor has run, and the node has its lists of shares and of
// containers.
func (c *Core) fixState() (fixState, bool) {
	c.checksMu.Lock()
	checks, checked := slices.Clone(c.checks), c.checked
	c.checksMu.Unlock()
	shares, sharesListed := c.shareFolders.list()
	ports, portsListed := c.reconciler.Ports()
	devs, devsListed := c.reconciler.Shares()
	if !checked || !sharesListed || !portsListed || !devsListed {
		return fixState{}, false
	}
	if check, shown := c.shareFolders.doctorCheck(); shown {
		checks = append(checks, check)
	}
	return fixStateOf(checks, shares, ports, devs), true
}

// checkAgain has this node's checks run again, once a run of the fix
// helper ends: its share folders' at once, and its Doctor's, which it
// wakes.
func (c *Core) checkAgain() {
	c.shareFolders.checkAll()
	select {
	case c.doctorDue <- struct{}{}:
	default:
	}
}
