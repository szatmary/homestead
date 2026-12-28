package workload

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/failurelog"
)

// PassInterval is how often the reconciler runs a pass when nothing else
// calls for one.
const PassInterval = 10 * time.Second

// StartLimit is the least time between two starts the reconciler gives a
// container's unit, so one that keeps failing is started again once a
// minute, not on every pass. A changed file lifts it: its unit is
// restarted at once.
const StartLimit = time.Minute

// ReloadLimit is the least time between two reloads the reconciler makes
// while a problem elsewhere keeps a container's unit away
// (Refusal.Elsewhere): once that problem is fixed, the next reload makes the
// unit, and the container starts, with no reload by hand (spec §6.12). A
// changed file reloads at once.
const ReloadLimit = time.Minute

// The calls for the node as a whole that a pass makes, as their failures
// name them.
const (
	callList   = "listing this node's containers"
	callReload = "reloading the engine"
	// callPortStart: a failure is taken as the default limit, 1024.
	callPortStart = "reading the lowest port this node may listen on"
	// callStorage: a failure stops each container with folders, which waits
	// (noStorageClient).
	callStorage = "mounting folders"
	// callSecrets: a failure is tried again on the next pass; a container
	// whose Podman secret is missing meanwhile fails to start.
	callSecrets = "giving the engine its containers' secrets"
)

// noStorageClient is the detail of a container with folders while the node
// can't mount any (callStorage).
const noStorageClient = "waiting for its storage: the storage client doesn't answer"

// noListYet is the detail of a stopped container with folders while the node
// has no list yet, which alone says what to mount (runInstalled).
const noListYet = "waiting for its storage: no list yet"

// noSecretValue is the detail of a container that names a secret the
// node's list names no value ID of (hold), or that names one while the node
// has no list yet (runInstalled).
const noSecretValue = "waiting for a secret"

// defaultPortStart is the lowest unprivileged port when the node cannot say.
const defaultPortStart = 1024

// waitingFor is the detail of a container that uses the network of name,
// while that one does not run.
func waitingFor(name string) string { return "waiting for " + name }

// Reconciler runs this node's containers through its Engine, and reports
// the state of each (spec §6.4). Its inputs are the containers the node is
// to run (SetList), the Doctor's checks (SetChecks), and the containers
// whose files the engine has installed. Run makes the node match them, a
// pass at a time. A container with folders is started only once its Storage
// has mounted them, which needs the list, and is stopped when they aren't.
//
// Until SetChecks, it does not know whether the node can run containers:
// it touches nothing, and reports nothing. Until SetList, the node has no
// list yet, which is never taken for an empty one (step 1). A container that
// names a secret is started only once the list names a value ID of each
// secret it names; a lookup of a value (SecretValues), which only blanks a
// failed run's log, or says a value it names is lost, never stops it.
type Reconciler struct {
	engine  Engine
	storage Storage
	values  SecretValues
	clock   clock.Clock
	// nodeFailures logs the failures of the calls for the node as a whole,
	// by call; containerFailures those of the calls for each container, by
	// container.
	nodeFailures      *failurelog.Log[string]
	containerFailures *failurelog.Log[string]
	due               chan struct{} // a pass is called for; holds one
	running           atomic.Bool   // whether Run runs

	mu       sync.Mutex
	list     []Spec            // the containers the node is to run
	listed   bool              // whether SetList has been called
	checks   []doctor.Check    // the Doctor's latest checks
	checked  bool              // whether SetChecks has been called
	statuses []Status          // as the last pass found them, sorted by name
	runs     uint64            // the starts given to units since the daemon started, of every container
	logRuns  map[string]logRun // what each container's logs may hold, by container (LogSecrets)
	given    map[string]given  // the listed containers' LogRecords
	givens   uint64            // the last given.id

	// Only Run's goroutine uses the rest.
	containers map[string]*container // what the passes remember of each container
	// reloadDue is whether a file changed or was removed, or a reload
	// failed, and the engine has not reloaded since. It is true at first: a
	// daemon that stopped between a write and its reload left one due, and
	// the file it wrote is no change to the next.
	reloadDue bool
	reloaded  time.Time // when the reconciler last reloaded the engine; zero until it has
	// secrets are the engine's secrets as the last SyncSecrets made them,
	// by Podman name; nil until one has worked, and after one failed, which
	// may have made some of what it was given. The engine is given them
	// again only once the list's differ (syncSecrets).
	secrets map[string]string
	// refusals reads the engine's Refusals for the pass that runs, once at
	// most: the first container that needs them reads them, and the answer,
	// or the error, serves every other.
	refusals func() (Refusals, error)
	// lookupFailed is whether a lookup of a value (SecretValues) failed in
	// the pass that runs, as while the store can't be reached: the pass then
	// looks up no more, so that it doesn't wait on a store that's away once
	// per container (blanker). A value lost for good is no such failure.
	lookupFailed bool
}

// container is what the reconciler remembers of a container between
// passes, since the daemon started.
type container struct {
	restartDue  bool      // Homestead calls for its unit to be restarted (restartNow), and it has not been since
	lastStart   time.Time // the last start given its unit since restartNow; zero if none
	startErr    error     // the error of that start, while its unit still needs one
	seenRunning bool      // whether its unit has been seen to run (observe)
	restarts    int       // Status.Restarts
	systemdSeen bool      // whether its unit's SystemdRestarts has been read
	systemd     int       // its unit's SystemdRestarts, as last read
	// refusal is the engine's reason for making no unit of its file, read
	// since the engine last reloaded; nil while none is known. Any reload can
	// change any unit, and someone else's broken file can be the reason, so
	// each reload ends every container's. A reload by someone else can make
	// the unit too, so finding it ends the container's, and a later refusal
	// is read afresh (spec §6.12).
	refusal *Refusal
	// failure is what the container shows for the failed run last read, so
	// that each run is read once; nil if none was, or its read failed. It
	// lasts as long as the container is in the list (spec §5.11).
	failure *failure
	// record is what a start of it keeps beside its logs, as the list last
	// gave it: its secrets, with the IDs of their values, among them
	// (blanker). It is nil before a list: a pass with no list runs only a
	// container whose file names no secret, so no log of a run given a value
	// is read before the list says which (runInstalled).
	record *LogRecord
}

// logRun is what the reconciler says of the run whose logs a container has
// (LogSecrets).
type logRun struct {
	written bool        // whether the last Write of its file worked, and none of other uses has begun since
	uses    []SecretUse // the uses that file was written with
	run     uint64      // Reconciler.runs as of the last start given to its unit; 0 if none
	files   *LogRecord  // what is kept beside the log files; nil if nothing is
	unread  bool        // files couldn't be read
}

// holdsLinesOf says whether the log files are known to hold no lines but
// those of the container want is of, given want's secrets. Files with no
// record were made before records were kept: only a container with no secrets
// is taken to have made them.
func (l logRun) holdsLinesOf(want LogRecord) bool {
	switch {
	case l.unread:
		return false
	case l.files == nil:
		return len(want.Secrets) == 0
	}
	return l.files.equal(want)
}

// given is the LogRecord that the list gives a container, and which it is:
// each time it changes it has a new id. before is the id of the one it
// replaced; 0 if the container was not listed then, or was another of the
// name.
type given struct {
	record     LogRecord
	id, before uint64
}

// failure is what one run of a container's unit that failed shows.
type failure struct {
	invocation string // the run's invocation ID
	// detail is the container's detail for the run: the last lines it
	// wrote, as FailedRun read them, with the values of the container's
	// secrets blanked (blanker); or, if a value it names is lost, the
	// lookup's words.
	detail string
}

// NewReconciler returns the Reconciler of e, whose containers' folders s
// mounts, and whose secrets' values v looks up. It logs the failures of e's
// calls, and of s's, to log, at Error, once until their error changes, and
// their ends at Info.
func NewReconciler(e Engine, s Storage, v SecretValues, c clock.Clock, log *slog.Logger) *Reconciler {
	return &Reconciler{
		engine:            e,
		storage:           s,
		values:            v,
		clock:             c,
		nodeFailures:      failurelog.New[string](log, slog.LevelError, ""),
		containerFailures: failurelog.New[string](log, slog.LevelError, "container"),
		due:               make(chan struct{}, 1),
		containers:        map[string]*container{},
		reloadDue:         true,
		logRuns:           map[string]logRun{},
		given:             map[string]given{},
	}
}

// SetList sets the containers the node is to run, each named once, and
// calls for a pass. The first call ends "no list yet": from then on, a
// container not in the list is removed, and an empty list removes every
// one.
func (r *Reconciler) SetList(specs []Spec) {
	r.mu.Lock()
	r.list, r.listed = slices.Clone(specs), true
	last := r.given
	r.given = make(map[string]given, len(specs))
	for _, s := range specs {
		g, ok := last[s.Name]
		if record := s.logRecord(); !ok || !g.record.equal(record) {
			r.givens++
			now := given{record: record, id: r.givens}
			if ok && g.record.Created.Equal(record.Created) {
				now.before = g.id
			}
			g = now
		}
		r.given[s.Name] = g
	}
	r.mu.Unlock()
	r.wake()
}

// SetChecks sets the Doctor's latest checks, and calls for a pass. A check
// that failed, a note included, blocks every container, unless it names
// containers (doctor.Blocking).
func (r *Reconciler) SetChecks(checks []doctor.Check) {
	r.mu.Lock()
	r.checks, r.checked = slices.Clone(checks), true
	r.mu.Unlock()
	r.wake()
}

// Ports returns the host ports the current list publishes, sorted, each
// once; and whether there is a list, which there is not until SetList is
// first called.
func (r *Reconciler) Ports() ([]uint16, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var ports []uint16
	for _, s := range r.list {
		for _, p := range s.Ports {
			ports = append(ports, p.Port)
		}
	}
	slices.Sort(ports)
	return slices.Compact(ports), r.listed
}

// Shares returns the shares the current list names, sorted by name, each
// once: the first spec's that names it; and whether there is a list, which
// there is not until SetList is first called.
func (r *Reconciler) Shares() ([]devices.Share, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return sharesOf(r.list), r.listed
}

// sharesOf returns the shares that list names, as Shares does.
func sharesOf(list []Spec) []devices.Share {
	var shares []devices.Share
	for _, s := range list {
		for _, d := range s.Devices {
			if !slices.ContainsFunc(shares, func(o devices.Share) bool { return o.Name == d.Name }) {
				shares = append(shares, d)
			}
		}
	}
	slices.SortFunc(shares, func(a, b devices.Share) int { return strings.Compare(a.Name, b.Name) })
	return shares
}

// LowPortsCheck is the Doctor's check of the current list's ports against
// this node's limit (LowPorts), but for the stopped containers'.
func (r *Reconciler) LowPortsCheck(ctx context.Context) doctor.Check {
	r.mu.Lock()
	list := r.list
	r.mu.Unlock()
	return LowPorts(toRun(list), r.portStart(ctx))
}

// DevicesCheck is the Doctor's check of the devices the current list's
// containers use (Engine.DevicesCheck), but for the stopped ones; shown is
// false if they use none. A failure names the containers that use a share
// that fails, sorted: those alone are held back.
func (r *Reconciler) DevicesCheck(ctx context.Context) (check doctor.Check, shown bool) {
	r.mu.Lock()
	list := toRun(r.list)
	r.mu.Unlock()
	check, failing, shown := r.engine.DevicesCheck(ctx, sharesOf(list))
	if check.OK || len(failing) == 0 {
		return check, shown
	}
	for _, s := range list {
		if slices.ContainsFunc(s.Devices, func(d devices.Share) bool { return slices.Contains(failing, d.Name) }) {
			check.Containers = append(check.Containers, s.Name)
		}
	}
	slices.Sort(check.Containers)
	return check, shown
}

// portStart reads the lowest port this node's processes may listen on. One
// it cannot read is logged, and taken as defaultPortStart.
func (r *Reconciler) portStart(ctx context.Context) uint16 {
	start, err := r.engine.PortStart(ctx)
	if err != nil {
		r.nodeFailures.Failed(callPortStart, callPortStart+" failed; taking it as 1024", err)
		return defaultPortStart
	}
	r.nodeFailures.Recovered(callPortStart, callPortStart+" works again")
	return start
}

// wake calls for a pass, unless one is called for already.
func (r *Reconciler) wake() {
	select {
	case r.due <- struct{}{}:
	default: // a pass is called for already
	}
}

// Run runs a pass at once, then after each SetList or SetChecks, and every
// PassInterval, until ctx ends. Passes never overlap, and a pass covers
// every call for one made before it starts. The engine's failures are the
// containers' statuses, and logged, never Run's: it returns nil once ctx
// ends. One Run runs at a time: a second, while one runs, panics.
func (r *Reconciler) Run(ctx context.Context) error {
	if !r.running.CompareAndSwap(false, true) {
		panic("workload: Run: the reconciler runs already")
	}
	defer r.running.Store(false)
	tick := r.clock.NewTicker(PassInterval)
	defer tick.Stop()
	for {
		r.pass(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-r.due:
		case <-tick.C():
		}
	}
}

// NamesSecret says whether a container of the node's list names the secret
// name, and whether the node has its list yet.
func (r *Reconciler) NamesSecret(name string) (named, listed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.list {
		if slices.ContainsFunc(s.Secrets, func(use SecretUse) bool { return use.Name == name }) {
			return true, true
		}
	}
	return false, r.listed
}

// LogSecrets returns the secrets whose values the logs of the container name
// may hold, and the number of its run, which rises at each start the
// reconciler gives its unit. ok is false while that isn't known: until its
// file is written with the uses the list names, and until a start, if its
// log files aren't known to be of the container the list has, given those
// values and no others (LogRecord). A restart that changes no
// secret leaves ok as it is, since the run that ends and the one that begins
// hold the same values. It is safe to call from any goroutine.
func (r *Reconciler) LogSecrets(name string) (uses []SecretUse, run uint64, ok bool) {
	l := r.logSecrets(name)
	return l.uses, l.run, l.ok
}

// logSecrets is what LogSecrets returns, and whether the list has the
// container.
type logSecrets struct {
	listed bool
	uses   []SecretUse
	run    uint64
	// id and before are given's: a run of the container's that ended was
	// given the values of before or id, or others that aren't known.
	id, before uint64
	ok         bool
}

func (r *Reconciler) logSecrets(name string) logSecrets {
	r.mu.Lock()
	defer r.mu.Unlock()
	g, ok := r.given[name]
	if !ok {
		return logSecrets{}
	}
	l := r.logRuns[name]
	return logSecrets{
		listed: true,
		uses:   slices.Clone(l.uses),
		run:    l.run,
		id:     g.id,
		before: g.before,
		ok:     l.written && slices.Equal(l.uses, g.record.Secrets) && l.holdsLinesOf(g.record),
	}
}

// readLogRecord takes in what is kept beside the log files of the container
// name, and returns whether a start is owed: they may hold another
// container's lines, or other values, than want says, or are of a run begun
// before the last restart the user called for. If they are of a later one, a
// leader that missed it gave want, and want takes it in, so that the next
// start's record keeps it. Files with no record were made before records were
// kept, or there are none: the start that gives them one is owed only for a
// restart.
func (r *Reconciler) readLogRecord(name string, want *LogRecord) (owed bool, err error) {
	files, err := r.engine.LogRecord(name)
	r.updateLogRun(name, func(l *logRun) { l.files, l.unread = files, err != nil })
	if err != nil {
		return false, fmt.Errorf("read what its logs are of: %w", err)
	}
	if files == nil {
		return !want.Restarted.IsZero(), nil
	}
	later := want.Restarted.Compare(files.Restarted)
	if later < 0 {
		want.Restarted = files.Restarted
	}
	return !files.equal(*want) || later > 0, nil
}

// updateLogRun changes what LogSecrets says of the container name.
func (r *Reconciler) updateLogRun(name string, change func(l *logRun)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	l := r.logRuns[name]
	change(&l)
	r.logRuns[name] = l
}

// Statuses returns the status of each container, as the last pass found
// it, sorted by name. It is a copy, and safe to call from any goroutine.
func (r *Reconciler) Statuses() []Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.statuses)
}

// pass runs spec §6.4's steps 1 to 5 once. A container that publishes a port
// below the node's lowest unprivileged port is blocked alone (runList). A
// pass cut short because ctx ended reports and logs nothing: the node stops,
// and no call failed.
func (r *Reconciler) pass(ctx context.Context) {
	select {
	case <-r.due: // this pass covers the call for it
	default:
	}
	r.mu.Lock()
	list, listed, checks, checked := r.list, r.listed, r.checks, r.checked
	r.mu.Unlock()
	if !checked {
		return
	}
	if check, blocked := doctor.Blocking(checks); blocked {
		r.report(r.blocked(ctx, list, check))
		return
	}
	r.refusals = sync.OnceValues(func() (Refusals, error) { return r.engine.Refusals(ctx) })
	r.lookupFailed = false
	var o *outcome
	if listed {
		o = r.runList(ctx, list)
	} else {
		o = r.runInstalled(ctx)
	}
	if ctx.Err() != nil {
		return
	}
	r.log(o)
	r.report(o.statuses)
}

// blocked returns the status of each container in list on a node whose
// failed check is check (step 2): blocked, naming the reason. With no list
// yet, the node starts nothing, so it reports nothing. A stopped container is
// stopped, unless its file is still there: the node can't stop it now.
func (r *Reconciler) blocked(ctx context.Context, list []Spec, check doctor.Check) []Status {
	detail := check.Name + ": " + check.Found
	if check.Note {
		detail = check.Fix
	}
	var installed []string
	var err error
	if len(toRun(list)) < len(list) {
		installed, err = r.engine.Installed(ctx)
	}
	statuses := make([]Status, len(list))
	for i, s := range list {
		statuses[i] = Status{Name: s.Name, State: StateBlocked, Detail: detail, Restarts: r.container(s.Name).restarts}
		if s.Stopped && err == nil && !slices.Contains(installed, s.Name) {
			statuses[i].State, statuses[i].Detail = StateStopped, ""
		}
	}
	return statuses
}

// runInstalled is a pass with no list yet (step 1): the node runs what its
// files say, starting each container installed by step 4's rules, and
// reports those. It writes and removes nothing, and reloads the engine only
// for a problem elsewhere (reloadForElsewhere). A container whose file needs
// what only the list gives is never started (waitForList): folders, since
// only the list says what to mount, and secrets, whose values Podman's lookup
// gets from the daemon only once it has the list. One whose file has it use
// another's network is not started unless that one runs, since systemd would
// start that one with it.
func (r *Reconciler) runInstalled(ctx context.Context) *outcome {
	o := newOutcome()
	names, err := r.engine.Installed(ctx)
	o.called(callList, err)
	if r.reloadForElsewhere() {
		r.reload(ctx, o) // a failure is the node's, in o
	}
	for _, name := range names {
		c := r.container(name)
		needs, err := r.engine.Needs(ctx, name)
		switch {
		case err != nil:
			o.add(c.failed(name, err.Error(), time.Time{}), fmt.Errorf("read its file: %w", err))
		case needs.Folders:
			o.add(r.waitForList(ctx, name, c, noListYet))
		case needs.Secrets:
			o.add(r.waitForList(ctx, name, c, noSecretValue))
		case needs.NetworkOf != "":
			u, err := r.engine.State(ctx, needs.NetworkOf)
			switch {
			case err != nil:
				o.add(c.failed(name, err.Error(), time.Time{}), fmt.Errorf("read the unit of %s: %w", needs.NetworkOf, err))
			case !isRunning(u.Active):
				o.add(r.waitForList(ctx, name, c, waitingFor(needs.NetworkOf)))
			default:
				o.add(r.runUnit(ctx, name, c, time.Time{}, u.ActiveSince))
			}
		default:
			o.add(r.runUnit(ctx, name, c, time.Time{}, time.Time{}))
		}
	}
	return o
}

// waitForList returns the status of the container name, whose file needs
// what only the list gives, in a pass with no list yet. Its unit is never
// started: its folders may not be mounted, and it would write under their
// mount points; or Podman's lookup of a secret's value would fail, and that
// failed start would hold back the one the list allows (mayStart). One that
// needs a start is blocked until the list comes, with detail. One that runs
// is left to run: the storage-client, a process of its own, keeps its mounts
// while the daemon restarts, and the first list's Mount says whether they
// are ready; Podman looked up its secrets' values when it started.
func (r *Reconciler) waitForList(ctx context.Context, name string, c *container, detail string) (Status, error) {
	u, err := r.read(ctx, name, c)
	if err != nil || !u.Found {
		return r.unitStatus(ctx, name, c, u, err)
	}
	if c.needsStart(u) {
		return Status{Name: name, State: StateBlocked, Detail: detail, Restarts: c.restarts}, nil
	}
	return r.status(ctx, name, c, u, nil)
}

// runList is a pass with a list (steps 3 to 5): it makes the files match
// list, reloads the engine if any changed, or for a problem elsewhere
// (reloadForElsewhere), then starts what should run, and reports each
// container in list. The containers that left the list are removed, and the
// stopped ones uninstalled (uninstall), before the folders are mounted, so
// that their units stop while their folders are still there, and the engine
// is given the list's secrets before any file is written (syncSecrets). A
// container that names a secret the list names no value ID of, or whose
// folders aren't ready, is stopped, and its file left as it is, until the
// list names one, or they are (hold). So is one that uses another's network,
// which it may not, or which does not run: those whose networks others use
// are started first.
func (r *Reconciler) runList(ctx context.Context, list []Spec) *outcome {
	o := newOutcome()
	listed := make(map[string]bool, len(list))
	for _, s := range list {
		listed[s.Name] = true
	}
	for name := range r.containers {
		if !listed[name] {
			delete(r.containers, name)
		}
	}
	r.mu.Lock()
	maps.DeleteFunc(r.logRuns, func(name string, _ logRun) bool { return !listed[name] })
	r.mu.Unlock()

	installed, err := r.engine.Installed(ctx)
	o.called(callList, err)
	for _, name := range installed {
		if listed[name] {
			continue
		}
		if err := r.engine.Remove(ctx, name); err != nil {
			o.failing[name] = fmt.Errorf("remove it: %w", err)
			continue
		}
		r.reloadDue = true
	}
	for _, s := range list {
		if s.Stopped {
			// Files that can't be listed may be there.
			o.add(r.uninstall(ctx, s, err != nil || slices.Contains(installed, s.Name)))
		}
	}
	r.syncSecrets(ctx, list, o)

	mounted, mountErr := r.storage.Mount(ctx, list)
	o.called(callStorage, mountErr)

	start := r.portStart(ctx)
	written := make([]Spec, 0, len(list))  // the containers whose files are the list's
	mountedSince := map[string]time.Time{} // of each one with folders
	recordErrs := map[string]error{}       // of each one whose readLogRecord failed
	for _, s := range toRun(list) {
		c := r.container(s.Name)
		c.record = new(s.logRecord())
		if low := s.lowPorts(start); len(low) > 0 {
			detail := fmt.Sprintf("port %d below %d: %s", low[0], start, doctor.FixCommand)
			o.add(Status{Name: s.Name, State: StateBlocked, Detail: detail, Restarts: c.restarts}, nil)
			continue
		}
		if !s.hasValueIDs() {
			o.add(r.hold(ctx, s.Name, c, noSecretValue))
			continue
		}
		if why := networkProblem(s, list); why != "" {
			o.add(r.hold(ctx, s.Name, c, why))
			continue
		}
		if len(s.Folders()) > 0 {
			st := storageState(s.Name, mounted, mountErr)
			if !st.Ready {
				o.add(r.hold(ctx, s.Name, c, st.Detail))
				continue
			}
			mountedSince[s.Name] = st.Since
		}
		// Before the file: once it is there, systemd's own restart of the unit
		// can give the container the new values.
		r.updateLogRun(s.Name, func(l *logRun) {
			l.written = l.written && slices.Equal(l.uses, s.Secrets)
		})
		changed, err := r.engine.Write(ctx, s)
		if err != nil {
			o.add(c.failed(s.Name, err.Error(), time.Time{}), fmt.Errorf("write its file: %w", err))
			continue
		}
		if changed {
			c.restartNow()
			r.reloadDue = true
		}
		// The last daemon may have written the file, or another and then this
		// one again, and stopped before the restart; or the container was made
		// again, with the same file; or the user restarted it.
		owed, err := r.readLogRecord(s.Name, c.record)
		if err != nil {
			recordErrs[s.Name] = err
		}
		if owed && !c.restartDue {
			c.restartNow()
		}
		r.updateLogRun(s.Name, func(l *logRun) {
			l.written, l.uses = true, s.Secrets
		})
		written = append(written, s)
	}

	var reloadErr error
	if r.reloadDue || r.reloadForElsewhere() {
		reloadErr = r.reload(ctx, o)
	}

	// Those that use another's network last: whose network they use has
	// then been started, if this pass could.
	slices.SortStableFunc(written, func(a, b Spec) int { return strings.Compare(a.NetworkOf, b.NetworkOf) })
	for _, s := range written {
		name, c := s.Name, r.container(s.Name)
		if reloadErr != nil && c.restartDue {
			// Its unit would restart from its old file: it waits for the
			// reload, whose failure is logged as the node's.
			o.add(c.failed(name, reloadErr.Error(), time.Time{}), nil)
			continue
		}
		var networkSince time.Time
		if s.NetworkOf != "" {
			// One whose file isn't the list's, or that hasn't been restarted
			// since it changed, may run with another network than the list's.
			current := slices.ContainsFunc(written, func(o Spec) bool { return o.Name == s.NetworkOf }) && !r.container(s.NetworkOf).restartDue
			u, err := r.engine.State(ctx, s.NetworkOf)
			if err != nil {
				o.add(c.failed(name, err.Error(), time.Time{}), fmt.Errorf("read the unit of %s: %w", s.NetworkOf, err))
				continue
			}
			if !current || !isRunning(u.Active) {
				o.add(r.hold(ctx, name, c, waitingFor(s.NetworkOf)))
				continue
			}
			networkSince = u.ActiveSince
		}
		st, err := r.runUnit(ctx, name, c, mountedSince[name], networkSince)
		o.add(st, cmp.Or(err, recordErrs[name]))
	}
	return o
}

// uninstall takes the unit of s, a stopped container, off the node, if its
// file is installed, and returns its status. With no unit, nothing starts it,
// on this daemon or the next, and its logs stay as their record says.
func (r *Reconciler) uninstall(ctx context.Context, s Spec, installed bool) (Status, error) {
	c := r.container(s.Name)
	if installed {
		if err := r.engine.Uninstall(ctx, s.Name); err != nil {
			return c.failed(s.Name, err.Error(), time.Time{}), fmt.Errorf("stop it: %w", err)
		}
		r.reloadDue = true
	}
	_, err := r.readLogRecord(s.Name, new(s.logRecord()))
	r.updateLogRun(s.Name, func(l *logRun) { l.written, l.uses = true, s.Secrets })
	return Status{Name: s.Name, State: StateStopped, Restarts: c.restarts}, err
}

// networkProblem returns why s may not use the network it names, by what
// list says of that container, or "": it must be listed, to run, in s's
// group, and with a network of its own.
func networkProblem(s Spec, list []Spec) string {
	if s.NetworkOf == "" {
		return ""
	}
	i := slices.IndexFunc(list, func(o Spec) bool { return o.Name == s.NetworkOf })
	switch {
	case i < 0 || list[i].Stopped:
		return waitingFor(s.NetworkOf)
	case list[i].Group != s.Group:
		return s.NetworkOf + " is not in its group"
	case list[i].NetworkOf != "":
		return s.NetworkOf + " uses another's network"
	}
	return ""
}

// storageState returns the state of the folders of the container name, from
// what Mount returned: mounted, or err. A container with folders that Mount
// has no state for is a bug in the Storage, and panics.
func storageState(name string, mounted map[string]StorageState, err error) StorageState {
	if err != nil {
		return StorageState{Detail: noStorageClient}
	}
	st, ok := mounted[name]
	if !ok {
		panic("workload: Storage.Mount gave no state for container " + name + ", which has folders")
	}
	return st
}

// syncSecrets gives the engine the secrets that list's containers name
// (wantedSecrets), unless they are those it last gave it: so Podman lists
// its secrets only when they change, not on each pass.
func (r *Reconciler) syncSecrets(ctx context.Context, list []Spec, o *outcome) {
	wanted := wantedSecrets(list)
	if r.secrets != nil && maps.Equal(r.secrets, wanted) {
		return
	}
	err := r.engine.SyncSecrets(ctx, wanted)
	o.called(callSecrets, err)
	r.secrets = nil
	if err == nil {
		r.secrets = wanted
	}
}

// wantedSecrets returns the Podman secret of each secret that a container
// of list names, of the value ID the list names, by its name
// (PodmanSecretName): the secret it is for. A secret the list names no
// value ID of, whose containers wait for it (hasValueIDs), has none, and
// neither has a secret file's: the node writes the file itself.
func wantedSecrets(list []Spec) map[string]string {
	wanted := map[string]string{}
	for _, s := range list {
		for _, use := range s.Secrets {
			if !use.File && use.ValueID != "" {
				wanted[PodmanSecretName(use.Name, use.ValueID)] = use.Name
			}
		}
	}
	return wanted
}

// hasValueIDs says whether the list names a value ID of each secret that s
// names: a secret with no record has none, and its Podman secret is never
// made (wantedSecrets). It looks up no value: Podman looks each up as the
// container starts.
func (s Spec) hasValueIDs() bool {
	return !slices.ContainsFunc(s.Secrets, func(use SecretUse) bool { return use.ValueID == "" })
}

// hold stops the unit of the container name, which can't run yet, and
// returns its status: blocked, with detail, why: its folders aren't ready,
// or the list names no value ID of a secret it names. Once it can run, it
// is started at once, which is no restart of its own (restartNow).
func (r *Reconciler) hold(ctx context.Context, name string, c *container, detail string) (Status, error) {
	if err := r.engine.Stop(ctx, name); err != nil {
		return c.failed(name, err.Error(), time.Time{}), fmt.Errorf("stop its unit while it waits (%s): %w", detail, err)
	}
	c.restartNow()
	return Status{Name: name, State: StateBlocked, Detail: detail, Restarts: c.restarts}, nil
}

// reload reloads the engine, adding the call to o, and returns its error.
// Once it reloads, no container's reason for having no unit holds: any
// reload can change any unit.
func (r *Reconciler) reload(ctx context.Context, o *outcome) error {
	err := r.engine.Reload(ctx)
	o.called(callReload, err)
	r.reloadDue = err != nil
	if err == nil {
		r.reloaded = r.clock.Now()
		for _, c := range r.containers {
			c.refusal = nil
		}
	}
	return err
}

// reloadForElsewhere says whether a reload is due for a problem elsewhere
// (spec §6.12): a container's unit is not found because of one, as the
// reason it keeps says, and the reconciler has made no reload for
// ReloadLimit, or none yet. Its own refused file is no such problem: fixing
// it writes the file, and the write reloads.
func (r *Reconciler) reloadForElsewhere() bool {
	if !r.reloaded.IsZero() && r.clock.Now().Sub(r.reloaded) < ReloadLimit {
		return false
	}
	for _, c := range r.containers {
		if c.refusal != nil && c.refusal.Elsewhere {
			return true
		}
	}
	return false
}

// runUnit starts the container's unit if it should run (step 4), and
// returns the container's status (step 5), with the error of its call that
// failed, if one did. A unit that runs since before mountedSince, when its
// folders were last mounted, is restarted at once: the files it had open are
// gone. mountedSince is zero for a container with no folders. So is one that
// runs, or was last started, since before networkSince, when the container
// whose network it uses last became active: that network is a new one.
// networkSince is zero for a container with a network of its own.
func (r *Reconciler) runUnit(ctx context.Context, name string, c *container, mountedSince, networkSince time.Time) (Status, error) {
	u, err := r.read(ctx, name, c)
	if err != nil || !u.Found {
		return r.unitStatus(ctx, name, c, u, err)
	}
	stale := isRunning(u.Active) && (u.ActiveSince.Before(mountedSince) || u.ActiveSince.Before(networkSince))
	if stale || !c.lastStart.IsZero() && c.lastStart.Before(networkSince) {
		c.restartNow()
	}
	if !c.needsStart(u) {
		c.startErr = nil // the unit needs no start now: a failed one is over
		return r.status(ctx, name, c, u, nil)
	}
	now := r.clock.Now()
	if !c.mayStart(now) {
		return r.status(ctx, name, c, u, nil)
	}
	restart := c.restartDue
	r.updateLogRun(name, func(l *logRun) {
		r.runs++
		l.run = r.runs
	})
	err = r.engine.Start(ctx, name, restart, c.record)
	if err != nil && ctx.Err() != nil {
		// Cut short because the node stops: no failure, and no start that
		// holds the next back. The next pass reads the unit and decides.
		return r.status(ctx, name, c, u, nil)
	}
	c.lastStart, c.startErr = now, err
	if c.startErr == nil {
		c.started(restart)
	}
	var recordErr error
	if c.record != nil {
		_, recordErr = r.readLogRecord(name, c.record)
	}
	if c.startErr != nil {
		return r.status(ctx, name, c, u, nil)
	}
	u, err = r.read(ctx, name, c)
	st, err := r.unitStatus(ctx, name, c, u, err)
	return st, cmp.Or(err, recordErr)
}

// unitStatus returns the container's status from what reading its unit
// returned, u or err, with the error of its call that failed, if one did. A
// unit that is not found is refused (step 5).
func (r *Reconciler) unitStatus(ctx context.Context, name string, c *container, u UnitState, err error) (Status, error) {
	if err == nil && !u.Found {
		return r.refused(ctx, name, c, u)
	}
	return r.status(ctx, name, c, u, err)
}

// refused returns the status of a container whose unit is not found, u:
// failed, with the engine's reason, read once a pass for every container that
// needs one (refusals). Nothing starts it until a reload makes its unit. A
// unit that still runs, from a file since refused, is stopped first: the node
// runs what the file says, or nothing (spec §6.12). That stop is no restart.
func (r *Reconciler) refused(ctx context.Context, name string, c *container, u UnitState) (Status, error) {
	if u.Active != "inactive" {
		if err := r.engine.Stop(ctx, name); err != nil {
			return c.failed(name, err.Error(), time.Time{}), fmt.Errorf("stop its unit: %w", err)
		}
	}
	if c.refusal == nil {
		refusals, err := r.refusals()
		if err != nil {
			detail := "no unit was made from the file, and reading why failed: " + err.Error()
			return c.failed(name, detail, time.Time{}), fmt.Errorf("read why no unit was made: %w", err)
		}
		refusal := refusals(name)
		c.refusal = &refusal
	}
	return c.failed(name, c.refusal.Detail, time.Time{}), nil
}

// status is the container's status (container.status), with the log of
// a failed unit's run as its detail (spec §5.11).
func (r *Reconciler) status(ctx context.Context, name string, c *container, u UnitState, err error) (Status, error) {
	s, err := c.status(name, u, err)
	if err == nil && c.startErr == nil && u.Active == "failed" {
		s.Detail = r.failedDetail(ctx, name, c, u)
	}
	return s, err
}

// failedDetail says why the container's unit, u, which failed, did: "failed: "
// and the last lines its run wrote to its logs, with the values of its
// secrets blanked (blanker). The logs are read once per run, which the
// invocation ID tells apart, blanked as they are read, and kept only
// blanked: they are shown as they are kept. A run that names a value lost
// for good shows systemd's result and the lookup's words instead, as
// Podman's start fails for it, and its log is not read. A log that cannot
// be read, or a unit with no run, is said, with systemd's result beside it,
// and is tried again on the next pass; so is a run whose secrets' values
// the lookup can't give now, or aren't known (LogSecrets), whose log is not
// read (withheld).
func (r *Reconciler) failedDetail(ctx context.Context, name string, c *container, u UnitState) string {
	if strings.Trim(u.InvocationID, "0") == "" {
		return unreadable(errors.New("the unit has no invocation ID"), u)
	}
	if c.failure == nil || c.failure.invocation != u.InvocationID {
		var uses []SecretUse
		if c.record != nil {
			if !r.logSecrets(name).ok {
				return withheld(u)
			}
			uses = c.record.Secrets
		}
		blank, err := r.blanker(ctx, uses)
		if lost, ok := errors.AsType[*ValueLostError](err); ok {
			c.failure = &failure{invocation: u.InvocationID, detail: fmt.Sprintf("failed (%s): %s", u.Result, lost.Words)}
			return c.failure.detail
		}
		if err != nil {
			return withheld(u)
		}
		lines, err := r.engine.FailedRun(ctx, name, u)
		if err != nil {
			return unreadable(err, u)
		}
		c.failure = &failure{invocation: u.InvocationID, detail: "failed: " + strings.Join(blank(lines), "\n")}
	}
	return c.failure.detail
}

// withheld is the detail of a failed unit whose run's log is not shown: the
// values its run was given, which the log may hold, can't be looked up now
// (blanker).
func withheld(u UnitState) string {
	return fmt.Sprintf("failed (%s)", u.Result)
}

// errLookupsFailed is blanker's error in a pass whose lookup of a value has
// failed already (Reconciler.lookupFailed).
var errLookupsFailed = errors.New("workload: a lookup of a value failed in this pass, which looks up no more")

// blanker is Blanker, by the pass's rule: after a lookup fails, but for a
// lost value, the pass looks up no more, and it is errLookupsFailed
// (Reconciler.lookupFailed).
func (r *Reconciler) blanker(ctx context.Context, uses []SecretUse) (func(lines []string) []string, error) {
	if len(uses) > 0 && r.lookupFailed {
		return nil, errLookupsFailed
	}
	blank, err := Blanker(ctx, r.values, uses)
	if _, lost := errors.AsType[*ValueLostError](err); err != nil && !lost && !errors.Is(err, errOtherValue) {
		r.lookupFailed = true
	}
	return blank, err
}

// unreadable is the detail of a failed unit whose run's log cannot be
// read, for the reason err.
func unreadable(err error, u UnitState) string {
	return fmt.Sprintf("failed; can't read its log: %v (systemd's result: %s)", err, u.Result)
}

// read reads the container's unit, and takes in what it says. A unit found
// ends the container's reason for having none.
func (r *Reconciler) read(ctx context.Context, name string, c *container) (UnitState, error) {
	u, err := r.engine.State(ctx, name)
	if err == nil && u.Found {
		c.observe(u)
		c.refusal = nil
	}
	return u, err
}

// container returns what the reconciler remembers of the container name,
// which it remembers from now on if it did not.
func (r *Reconciler) container(name string) *container {
	c, ok := r.containers[name]
	if !ok {
		c = &container{}
		r.containers[name] = c
	}
	return c
}

// log logs the failures in o, and the ends of those o no longer has.
func (r *Reconciler) log(o *outcome) {
	for _, c := range o.calls {
		if c.err != nil {
			r.nodeFailures.Failed(c.call, c.call+" failed", c.err)
		} else {
			r.nodeFailures.Recovered(c.call, c.call+" works again")
		}
	}
	r.containerFailures.Settle(o.failing, "an engine call for the container failed", "the engine's calls for the container work again")
}

// report keeps statuses, sorted by name, for Statuses.
func (r *Reconciler) report(statuses []Status) {
	slices.SortFunc(statuses, func(a, b Status) int { return strings.Compare(a.Name, b.Name) })
	r.mu.Lock()
	defer r.mu.Unlock()
	r.statuses = statuses
}

// outcome is what a pass that called the engine found.
type outcome struct {
	statuses []Status
	calls    []nodeCall       // the calls for the node as a whole, in the order made
	failing  map[string]error // the failed call of each container, by container
}

// nodeCall is a call for the node as a whole, and its error: nil if it
// worked.
type nodeCall struct {
	call string
	err  error
}

func newOutcome() *outcome {
	return &outcome{failing: map[string]error{}}
}

// called adds call, a call for the node as a whole, and err, its error: nil
// if it worked.
func (o *outcome) called(call string, err error) {
	o.calls = append(o.calls, nodeCall{call, err})
}

// add adds s, a container's status, and err, the container's failed call,
// if one failed.
func (o *outcome) add(s Status, err error) {
	o.statuses = append(o.statuses, s)
	if err != nil {
		o.failing[s.Name] = err
	}
}

// restartNow takes in that Homestead itself calls for the container's unit to
// be restarted, at once: its file changed, its folders were mounted anew, or
// it was stopped while its folders weren't ready. That restart is no
// restart of the container's own (started). The reason an old file got no
// unit ends with the reload a changed file calls for.
func (c *container) restartNow() {
	c.restartDue = true
	c.lastStart = time.Time{}
}

// needsStart says whether the container's unit, in state u, is to be
// started (step 4): restarted, if its file changed since it last was, or
// started, if it is inactive or failed.
func (c *container) needsStart(u UnitState) bool {
	return c.restartDue || u.Active == "inactive" || u.Active == "failed"
}

// mayStart says whether the container's unit may be started at now:
// StartLimit after its last start.
func (c *container) mayStart(now time.Time) bool {
	return c.lastStart.IsZero() || now.Sub(c.lastStart) >= StartLimit
}

// started takes in a start the reconciler gave the container's unit. It is
// a restart of the container unless Homestead called for it (restartNow), or
// the unit was never seen to run.
func (c *container) started(restart bool) {
	switch {
	case restart:
		c.restartDue = false
	case c.seenRunning:
		c.restarts++
	}
}

// observe takes in what u says of the container's unit: whether it runs, or
// ran since the reconciler last started it, and systemd's own restarts of
// it. A unit that became active after that start, by u.ActiveSince, which
// systemd keeps once the unit is no longer active, ran: one that crashes
// within a pass of its start is a run, and its next start a restart. One
// that never became active, as when its image cannot be pulled, did not
// run. Both times are the machine's wall clock. systemd's restarts before
// the daemon started are not counted, and a count lower than the last read
// began again from zero, at a start of the unit.
func (c *container) observe(u UnitState) {
	if isRunning(u.Active) || !c.lastStart.IsZero() && !u.ActiveSince.Before(c.lastStart) {
		c.seenRunning = true
	}
	switch {
	case !c.systemdSeen:
	case u.SystemdRestarts >= c.systemd:
		c.restarts += u.SystemdRestarts - c.systemd
	default:
		c.restarts += u.SystemdRestarts
	}
	c.systemdSeen, c.systemd = true, u.SystemdRestarts
}

// status returns the container's status, by spec §6.4's table, from what
// reading its unit returned, u, which is found, or err, and from its last
// start. It returns the error of the container's call that failed, too: the
// read, or the start.
func (c *container) status(name string, u UnitState, err error) (Status, error) {
	switch {
	case err != nil:
		return c.failed(name, err.Error(), time.Time{}), fmt.Errorf("read its unit's state: %w", err)
	case c.startErr != nil:
		return c.failed(name, c.startErr.Error(), c.nextStart()), fmt.Errorf("start its unit: %w", c.startErr)
	}
	s := Status{Name: name, Restarts: c.restarts}
	switch {
	case isRunning(u.Active):
		s.State, s.RunningSince = StateRunning, u.ActiveSince
	case u.Active == "activating":
		s.State = StateStarting
	case u.Active == "inactive" || u.Active == "deactivating":
		s.State = StateStopped
	case u.Active == "failed":
		s.State, s.Detail, s.NextStart = StateFailed, u.Result, c.nextStart()
	default:
		s.State, s.Detail = StateFailed, fmt.Sprintf("systemd reports the unit's state as %q", u.Active)
	}
	return s, nil
}

// failed returns the container's status, failed for detail, its unit to be
// started again at next: zero if no start is due at a time.
func (c *container) failed(name, detail string, next time.Time) Status {
	return Status{Name: name, State: StateFailed, Detail: detail, Restarts: c.restarts, NextStart: next}
}

// nextStart is when the container's unit may be started again: StartLimit
// after its last start.
func (c *container) nextStart() time.Time {
	return c.lastStart.Add(StartLimit)
}

// isRunning says whether systemd's ActiveState active is a running unit's.
func isRunning(active string) bool {
	return active == "active" || active == "reloading"
}
