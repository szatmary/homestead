package daemon

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/workload/workloadtest"
)

// noFixHelper is the fix helper of a node in a test that isn't about it:
// each run does nothing, and doesn't fail.
func noFixHelper() ([]byte, error) { return nil, nil }

// fakeHelper is the fix helper as a test runs it: each run is counted,
// and returns out and err, which the test sets.
type fakeHelper struct {
	mu   sync.Mutex
	runs int
	out  string
	err  error
}

func (h *fakeHelper) run() ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.runs++
	return []byte(h.out), h.err
}

func (h *fakeHelper) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.runs
}

// fails makes the helper's runs from now on fail, with out as their output.
func (h *fakeHelper) fails(out string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.out, h.err = out, errors.New("exit status 1")
}

// started has f take state, as a pass of runFixes does, waits for the run
// it starts, if any, and reports whether one started.
func started(f *rootFixes, state fixState) bool {
	done := f.start(state, func() {})
	if done == nil {
		return false
	}
	<-done
	return true
}

var (
	mediaShare     = records.Share{ID: "m", ShareRecord: &pb.ShareRecord{Path: "/srv/media"}}
	filmsShare     = records.Share{ID: "f", ShareRecord: &pb.ShareRecord{Path: "/srv/films"}}
	gpuShare       = devices.Share{Name: "mediaserver", Node: uuid.MustParse("00000000-0000-4000-8000-000000000001"), Path: "/sys/devices/pci0000:00/0000:00:02.0"}
	systemdOK      = doctor.Check{Name: "systemd", OK: true, Found: "257"}
	cantWriteMedia = doctor.Check{Name: doctor.ShareFoldersCheck, Found: "Homestead can't write /srv/media", Fix: doctor.FixCommand, Contained: true}
	noPodman       = doctor.Check{Name: "Podman", Found: "not installed", Fix: doctor.FixCommand}
	byHand         = doctor.Check{Name: "Linux", Found: "4.19", Fix: "a newer kernel"}
)

func newTestFixes(h *fakeHelper) *rootFixes {
	return newRootFixes(h.run, slog.New(slog.DiscardHandler))
}

// The daemon runs the fix helper once per distinct state: the first it
// knows, as it starts; a failure whose fix is sudo homestead fix; each
// change to those failures. The same state on later passes starts none,
// nor do the failures going away, with nothing removed: nothing is left
// to do. A failure with another fix is not the helper's.
func TestFixesRunOncePerState(t *testing.T) {
	h := &fakeHelper{}
	f := newTestFixes(h)
	shares := []records.Share{mediaShare, filmsShare}
	calm := fixStateOf([]doctor.Check{systemdOK, byHand}, shares, nil, nil)
	for _, step := range []struct {
		what  string
		state fixState
		runs  bool
	}{
		{"the first state the daemon knows", calm, true},
		{"the same state", calm, false},
		{"a failure whose fix is sudo homestead fix", fixStateOf([]doctor.Check{systemdOK, cantWriteMedia}, shares, nil, nil), true},
		{"the same failure on a later pass", fixStateOf([]doctor.Check{systemdOK, cantWriteMedia}, shares, nil, nil), false},
		{"the same failure on another pass", fixStateOf([]doctor.Check{cantWriteMedia, systemdOK}, shares, nil, nil), false},
		{"a changed set of failures", fixStateOf([]doctor.Check{cantWriteMedia, noPodman}, shares, nil, nil), true},
		{"the failures gone, nothing removed", calm, false},
	} {
		before := h.count()
		if got := started(f, step.state); got != step.runs || h.count() != before+btoi(step.runs) {
			t.Errorf("%s: started a run %v (runs %d → %d), want %v", step.what, got, before, h.count(), step.runs)
		}
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// A removal needs undoing though no check fails: a share deleted, made
// read-only, or moved, a container that published a port below 1024 gone,
// and a device share gone each start one run. A port above 1023 is no
// root's job.
func TestFixesRunWhenAnInputGoes(t *testing.T) {
	readOnly := records.Share{ID: "m", ShareRecord: &pb.ShareRecord{Path: "/srv/media", ReadOnly: true}}
	moved := records.Share{ID: "m", ShareRecord: &pb.ShareRecord{Path: "/srv/movies"}}
	base := fixStateOf([]doctor.Check{systemdOK}, []records.Share{mediaShare, filmsShare}, []uint16{80, 8080}, []devices.Share{gpuShare})
	for _, c := range []struct {
		what  string
		state fixState
		runs  bool
	}{
		{"a share deleted", fixStateOf([]doctor.Check{systemdOK}, []records.Share{filmsShare}, []uint16{80, 8080}, []devices.Share{gpuShare}), true},
		{"a share made read-only", fixStateOf([]doctor.Check{systemdOK}, []records.Share{readOnly, filmsShare}, []uint16{80, 8080}, []devices.Share{gpuShare}), true},
		{"a share moved", fixStateOf([]doctor.Check{systemdOK}, []records.Share{moved, filmsShare}, []uint16{80, 8080}, []devices.Share{gpuShare}), true},
		{"port 80 no longer published", fixStateOf([]doctor.Check{systemdOK}, []records.Share{mediaShare, filmsShare}, []uint16{8080}, []devices.Share{gpuShare}), true},
		{"a device share gone", fixStateOf([]doctor.Check{systemdOK}, []records.Share{mediaShare, filmsShare}, []uint16{80, 8080}, nil), true},
		{"port 8080 no longer published", fixStateOf([]doctor.Check{systemdOK}, []records.Share{mediaShare, filmsShare}, []uint16{80}, []devices.Share{gpuShare}), false},
	} {
		h := &fakeHelper{}
		f := newTestFixes(h)
		if !started(f, base) {
			t.Fatalf("%s: the first state started no run", c.what)
		}
		if got := started(f, c.state); got != c.runs || h.count() != 1+btoi(c.runs) {
			t.Errorf("%s: started a run %v (%d runs), want %v", c.what, got, h.count(), c.runs)
		}
	}
}

// A failed run puts a few words from the helper's last line, without its
// name, after what each failure it was for found, and the row still offers
// sudo homestead fix; a failure it was not for is left as it is. The same
// state doesn't run it again; a run that doesn't fail takes the words
// away.
func TestFixesFailedRunSaysWhy(t *testing.T) {
	h := &fakeHelper{}
	f := newTestFixes(h)
	shares := []records.Share{mediaShare}
	started(f, fixStateOf([]doctor.Check{systemdOK}, shares, nil, nil))
	h.fails("Network folders: Homestead can't write /srv/media\n  ACL entries for homestead on /srv/media\nhomestead-fix: Network folders: /srv/media: 1 failed\n")
	failing := fixStateOf([]doctor.Check{systemdOK, cantWriteMedia}, shares, nil, nil)
	if !started(f, failing) {
		t.Fatal("the failure started no run")
	}
	got := f.annotate([]doctor.Check{systemdOK, cantWriteMedia, noPodman, byHand})
	want := []doctor.Check{systemdOK, cantWriteMedia, noPodman, byHand}
	want[1].Found += ": Network folders: /srv/media: 1 failed"
	if !slices.EqualFunc(got, want, doctor.Check.Equal) {
		t.Errorf("the checks after a failed run = %+v, want %+v", got, want)
	}
	if started(f, failing) || h.count() != 2 {
		t.Errorf("the same state after a failed run started another (%d runs), want none", h.count())
	}

	h.mu.Lock()
	h.out, h.err = "", nil
	h.mu.Unlock()
	if !started(f, fixStateOf([]doctor.Check{systemdOK, cantWriteMedia, noPodman}, shares, nil, nil)) {
		t.Fatal("a changed set of failures started no run")
	}
	if got := f.annotate([]doctor.Check{cantWriteMedia}); got[0].Found != cantWriteMedia.Found {
		t.Errorf("the row after a run that didn't fail = %q, want %q", got[0].Found, cantWriteMedia.Found)
	}
}

// A failed run that no failing row was for, as one that only takes back
// what a deleted share had, or a helper missing while nothing fails,
// shows its words on a row of its own, which offers sudo homestead fix
// and holds back no container. The next run that doesn't fail takes it
// away.
func TestFixesFailedRunWithNoRowShowsOne(t *testing.T) {
	for _, c := range []struct {
		what string
		fail func(h *fakeHelper)
		want string
	}{
		{"a revoke that failed", func(h *fakeHelper) {
			h.fails("Network folders: Homestead no longer needs /srv/media\nhomestead-fix: Network folders: /srv/media: 1 failed\n")
		}, "Network folders: /srv/media: 1 failed"},
		{"a helper missing", func(h *fakeHelper) {
			h.mu.Lock()
			h.out, h.err = "", errHelperMissing
			h.mu.Unlock()
		}, "homestead-fix missing: sudo homestead install"},
	} {
		h := &fakeHelper{}
		f := newTestFixes(h)
		started(f, fixStateOf([]doctor.Check{systemdOK}, []records.Share{mediaShare}, nil, nil))
		c.fail(h)
		if !started(f, fixStateOf([]doctor.Check{systemdOK}, nil, nil, nil)) {
			t.Fatalf("%s: the share deleted started no run", c.what)
		}
		got := f.annotate([]doctor.Check{systemdOK, byHand})
		want := []doctor.Check{systemdOK, byHand, {Name: rootFixesCheck, Found: c.want, Fix: doctor.FixCommand, Contained: true}}
		if !slices.EqualFunc(got, want, doctor.Check.Equal) {
			t.Errorf("%s: the checks after the failed run = %+v, want %+v", c.what, got, want)
		}
		if blocking, ok := doctor.Blocking(got[2:]); ok {
			t.Errorf("%s: the row holds back every container: %+v", c.what, blocking)
		}

		h.mu.Lock()
		h.out, h.err = "", nil
		h.mu.Unlock()
		if !started(f, fixStateOf([]doctor.Check{systemdOK}, []records.Share{filmsShare}, nil, nil)) {
			t.Fatalf("%s: a share added started no run", c.what)
		}
		if got := f.annotate([]doctor.Check{systemdOK, byHand}); !slices.EqualFunc(got, []doctor.Check{systemdOK, byHand}, doctor.Check.Equal) {
			t.Errorf("%s: the checks after a run that didn't fail = %+v, want the row gone", c.what, got)
		}
	}
}

// A failed run's words go once none of the failures it was for still
// fails, as when a person ran sudo homestead fix meanwhile: no row is left
// with them, and the same failure coming back later shows none, and starts
// a run.
func TestFixesForgetAFailedRunOnceItsFailuresClear(t *testing.T) {
	h := &fakeHelper{}
	f := newTestFixes(h)
	shares := []records.Share{mediaShare}
	calm := fixStateOf([]doctor.Check{systemdOK}, shares, nil, nil)
	started(f, calm)
	h.fails("apt-get install -y podman\nhomestead-fix: E: Failed to fetch podman\n")
	if !started(f, fixStateOf([]doctor.Check{systemdOK, noPodman}, shares, nil, nil)) {
		t.Fatal("the failure started no run")
	}
	if started(f, calm) {
		t.Fatal("the failure gone, with the same inputs, started a run")
	}
	if got := f.annotate([]doctor.Check{systemdOK, byHand}); !slices.EqualFunc(got, []doctor.Check{systemdOK, byHand}, doctor.Check.Equal) {
		t.Errorf("the checks once the failure cleared = %+v, want no row of the failed run", got)
	}
	if got := f.annotate([]doctor.Check{systemdOK, noPodman}); got[1].Found != noPodman.Found {
		t.Errorf("the failure back = %q, want %q: the old run's words gone", got[1].Found, noPodman.Found)
	}
	if !started(f, fixStateOf([]doctor.Check{systemdOK, noPodman}, shares, nil, nil)) || h.count() != 3 {
		t.Errorf("the failure back started no run (%d runs), want one", h.count())
	}
}

// A run the helper ends at its time limit says so on its rows; a last line
// too long for a row is cut, and holds no control character.
func TestFixesSayWhatTheHelperEndedWith(t *testing.T) {
	long := "homestead-fix: Devices: " + strings.Repeat("the device \x1b[31mred ", 20) + "\n"
	for out, want := range map[string]string{
		"apt-get install -y podman\n...\nhomestead-fix: took longer than 10 minutes\n": "took longer than 10 minutes",
		long: "Devices: the device [31mred the device [31mred the device [31mred the device [3…",
	} {
		h := &fakeHelper{}
		f := newTestFixes(h)
		h.fails(out)
		started(f, fixStateOf([]doctor.Check{noPodman}, nil, nil, nil))
		if got := f.annotate([]doctor.Check{noPodman}); got[0].Found != noPodman.Found+": "+want {
			t.Errorf("the row after a run that ended %q = %q, want %q", out, got[0].Found, noPodman.Found+": "+want)
		}
	}
}

// A helper that isn't there, or isn't root's and setuid, fails the run
// with its own words, which the rows show, with no run of it.
func TestFixHelperMissingOrNotSetuid(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "plain")
	if err := os.WriteFile(plain, []byte("#!/bin/sh\necho ran\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		filepath.Join(dir, "missing"): "homestead-fix missing: sudo homestead install",
		plain:                         "homestead-fix not setuid: sudo homestead install",
	} {
		out, err := runHelperAt(path)
		if err == nil || err.Error() != want || len(out) != 0 {
			t.Errorf("runHelperAt(%s) = %q, %v; want no output, %q", path, out, err, want)
		}
		f := newRootFixes(func() ([]byte, error) { return runHelperAt(path) }, slog.New(slog.DiscardHandler))
		started(f, fixStateOf([]doctor.Check{noPodman}, nil, nil, nil))
		if got := f.annotate([]doctor.Check{noPodman}); got[0].Found != noPodman.Found+": "+want || got[0].Fix != doctor.FixCommand {
			t.Errorf("the row with the helper at %s = %+v, want Found %q, Fix %q", path, got[0], noPodman.Found+": "+want, doctor.FixCommand)
		}
	}
}

// One run at a time: a state taken while a run runs starts none, and the
// checks run again once a run ends.
func TestFixesRunOneAtATimeAndCheckAgain(t *testing.T) {
	release := make(chan struct{})
	runs := 0
	f := newRootFixes(func() ([]byte, error) {
		runs++
		<-release
		return nil, nil
	}, slog.New(slog.DiscardHandler))
	checked := make(chan struct{}, 1)
	done := f.start(fixStateOf([]doctor.Check{noPodman}, nil, nil, nil), func() { checked <- struct{}{} })
	if done == nil {
		t.Fatal("the first state started no run")
	}
	if f.start(fixStateOf([]doctor.Check{cantWriteMedia}, nil, nil, nil), func() {}) != nil {
		t.Error("a state taken while a run runs started another")
	}
	close(release)
	<-done
	select {
	case <-checked:
	default:
		t.Error("the checks didn't run again once the run ended")
	}
	if runs != 1 {
		t.Errorf("%d runs, want 1", runs)
	}
}

// waitUntil fails the test unless cond holds within patience.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %v", what, patience)
		}
	}
}

// A node runs the fix helper on its own once its Doctor shows a failure
// whose fix is sudo homestead fix, and the node has its lists of shares
// and containers, then runs its checks again; the same state on later
// passes runs it no more. The failure's row says what the run failed with.
func TestCoreRunsTheFixHelper(t *testing.T) {
	clk := clock.NewFake(start)
	h := &fakeHelper{}
	h.fails("homestead-fix: E: Unable to locate package podman\n")
	cfg := testConfig(t.TempDir(), clk)
	cfg.FixHelper = h.run
	core, err := NewCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { core.Close() })
	if err := core.Bootstrap("first"); err != nil {
		t.Fatal(err)
	}
	engine := cfg.Engine.(*workloadtest.Engine)
	engine.SetChecks([]doctor.Check{systemdOK, noPodman})
	runTask(t, "the doctor", doctorOf(core))
	runTask(t, "root's jobs", core.runFixes)
	for range 3 {
		clk.Advance(membership.Interval)
		time.Sleep(20 * time.Millisecond)
	}
	if h.count() != 0 {
		t.Fatalf("the helper ran %d times before the node had its lists of shares and containers, want none", h.count())
	}
	engine.Take()
	core.reconciler.SetList(nil)
	core.shareFolders.set(nil)
	waitUntil(t, "the helper runs", func() bool {
		clk.Advance(membership.Interval)
		return h.count() > 0
	})
	waitUntil(t, "the Doctor runs again after the run", func() bool { return slices.Contains(engine.Take(), "Checks") })
	for range 5 {
		clk.Advance(membership.Interval)
		time.Sleep(20 * time.Millisecond)
	}
	if h.count() != 1 {
		t.Errorf("the helper ran %d times for one state, want 1", h.count())
	}
	i := slices.IndexFunc(core.selfStatus().Checks, func(c doctor.Check) bool { return c.Name == "Podman" })
	if i < 0 || core.selfStatus().Checks[i].Found != "not installed: E: Unable to locate package podman" {
		t.Errorf("the checks the heartbeats carry = %+v, want Podman's to say what the run failed with", core.selfStatus().Checks)
	}
}
