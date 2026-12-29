// Package workloadtest gives tests a workload.Engine in memory, which runs
// nothing on the machine, for the tests of the reconciler, of the daemon, and
// of what runs daemons; and a workload.Storage and workload.SecretValues in
// memory, for the reconciler's. Only tests import it.
package workloadtest

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/workload"
)

// CanRun are the Doctor's checks of a node that can run containers.
var CanRun = []doctor.Check{{Name: "Podman", OK: true, Found: "5.4.2"}, {Name: "systemd", OK: true, Found: "257"}}

// Engine is a workload.Engine in memory: the files Homestead wrote, by
// container, and the unit of each that a Reload makes, inactive. A file that
// Podman's generator makes no unit of (SetNoUnit) leaves the unit of an
// earlier file as it was, loaded no more: it may run on, as systemd keeps it.
// Once the generator makes the unit again (ClearNoUnit), a Reload makes it
// found again, as it was left. A start leaves a unit active from the clock's
// time, as though its job ran at once, with systemd's count of its restarts
// begun again from zero, as systemd's own start does. Its Checks are CanRun
// until SetChecks. It records each call but PortStart, DevicesCheck and Devices, which only
// read, and SyncSecrets, which TakeSecretSyncs gives apart. During may make a
// call do something more. It is safe to use from several goroutines at once.
type Engine struct {
	clock clock.Clock

	mu              sync.Mutex
	checks          []doctor.Check
	files           map[string][]byte             // by container
	folders         map[string][]string           // the folders each container's file binds
	namesSecret     map[string]bool               // whether each container's file names a secret: its spec has some
	networks        map[string]network            // each container's group, and whose network it uses
	units           map[string]workload.UnitState // by container
	foreign         map[string]bool               // the containers whose files Homestead did not write
	noUnit          map[string]workload.Refusal   // the containers whose files Podman's generator makes no unit of, and why, as Refusals gives it
	startsTo        map[string]string             // the ActiveState a start leaves a container's unit in, if not "active"
	failures        map[string]failedRun          // by container
	logsMade        int                           // how many pairs of log files there were
	logs            map[string]*logFiles          // the log files at each container's paths
	logRecords      map[string]workload.LogRecord // what is kept beside them
	portStart       uint16
	storageOutdated bool
	failingShares   []string // the shares DevicesCheck fails
	portErr         error    // what PortStart returns besides
	logRecordErr    error    // what LogRecord returns, and nothing else
	calls           []string // since the last Take: "Checks", "Installed", "Needs a", "Write a", "Remove a", "Uninstall a", "Stop a", "Reload", "Start a", "Restart a", "State a", "FailedRun a", "OpenLog a", "ResumeLog a", "Replaced a", "StartStorageClient", "RestartStorageClient", "Refusals", "PullImage i"
	during          map[string]func(ctx context.Context) error
	devices         []devices.Device    // what Devices returns
	secrets         map[string]string   // the engine's secrets, as SyncSecrets made them: by Podman name, the secret each is for
	secretSyncs     []map[string]string // since the last TakeSecretSyncs: what each SyncSecrets was given
	secretsErr      error               // what SyncSecrets returns, making nothing
	oldImages       []workload.OldImage // what OldImages returns
	imageDigests    map[string][]string // what ImageDigests returns
	pullsFrom       string              // what PullClusterImagesFrom was last given
}

// failedRun is what a container's logs hold of its last failed run: its
// lines, or why they cannot be read, and the exit status FailedRun was last
// given.
type failedRun struct {
	lines  []string
	err    error
	status int
}

var _ workload.Engine = (*Engine)(nil)

// New returns an Engine with no file, whose units start at c's time.
func New(c clock.Clock) *Engine {
	return &Engine{
		clock:       c,
		checks:      CanRun,
		files:       map[string][]byte{},
		folders:     map[string][]string{},
		namesSecret: map[string]bool{},
		networks:    map[string]network{},
		units:       map[string]workload.UnitState{},
		foreign:     map[string]bool{},
		noUnit:      map[string]workload.Refusal{},
		startsTo:    map[string]string{},
		failures:    map[string]failedRun{},
		logs:        map[string]*logFiles{},
		logRecords:  map[string]workload.LogRecord{},
		during:      map[string]func(context.Context) error{},
	}
}

// SetOldImages has images be what OldImages returns, whatever it is to keep.
func (e *Engine) SetOldImages(images ...workload.OldImage) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.oldImages = images
}

// OldImages returns what SetOldImages set and RemoveOldImages hasn't
// deleted, and records no call.
func (e *Engine) OldImages(context.Context, []string) ([]workload.OldImage, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.oldImages), nil
}

// RemoveOldImages deletes ids from the old images, if keep names none of
// them, returns those that are none, and records no call.
func (e *Engine) RemoveOldImages(_ context.Context, keep, ids []string) (notFound []string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	asked := func(i workload.OldImage) bool { return slices.Contains(ids, i.ID) }
	for _, i := range e.oldImages {
		if asked(i) && slices.ContainsFunc(i.Names, func(name string) bool { return slices.Contains(keep, name) }) {
			return nil, workload.ErrImageUsed
		}
	}
	for _, id := range ids {
		if !slices.ContainsFunc(e.oldImages, func(i workload.OldImage) bool { return i.ID == id }) {
			notFound = append(notFound, id)
		}
	}
	e.oldImages = slices.DeleteFunc(e.oldImages, asked)
	return notFound, nil
}

// PullImage does nothing but what During set for it, by "PullImage " and the
// image.
func (e *Engine) PullImage(ctx context.Context, image string) error {
	return e.call(ctx, "PullImage "+image)
}

// SetImageDigests has digests be what ImageDigests returns.
func (e *Engine) SetImageDigests(digests map[string][]string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.imageDigests = digests
}

// ImageDigests returns what SetImageDigests set, and records no call.
func (e *Engine) ImageDigests(context.Context) (map[string][]string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return maps.Clone(e.imageDigests), nil
}

// PullClusterImagesFrom keeps addr, and records no call.
func (e *Engine) PullClusterImagesFrom(addr string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pullsFrom = addr
	return nil
}

// PullsFrom returns what PullClusterImagesFrom was last given, "" before it
// was.
func (e *Engine) PullsFrom() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.pullsFrom
}

// call records call, then runs what During set for it, if anything, whose
// error is the call's.
func (e *Engine) call(ctx context.Context, call string) error {
	e.mu.Lock()
	e.calls = append(e.calls, call)
	during := e.during[call]
	e.mu.Unlock()
	if during == nil {
		return nil
	}
	return during(ctx)
}

// Checks returns the checks SetChecks last set, CanRun until then. During
// sets nothing for it.
func (e *Engine) Checks(context.Context) []doctor.Check {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, "Checks")
	return slices.Clone(e.checks)
}

func (e *Engine) Installed(ctx context.Context) ([]string, error) {
	if err := e.call(ctx, "Installed"); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Sorted(maps.Keys(e.files)), nil
}

// network is what a container's file says of its network.
type network struct{ group, of string }

func networkOf(s workload.Spec) network { return network{s.Group, s.NetworkOf} }

// Needs says what the file of the container name needs: folders and
// secrets, if the spec it was written or installed from has some.
func (e *Engine) Needs(ctx context.Context, name string) (workload.Needs, error) {
	if err := e.call(ctx, "Needs "+name); err != nil {
		return workload.Needs{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return workload.Needs{Folders: len(e.folders[name]) > 0, Secrets: e.namesSecret[name], NetworkOf: e.networks[name].of}, nil
}

// Write writes s's file, unless a file Homestead did not write has its name
// (SetForeign): that is workload.ErrForeignFile.
func (e *Engine) Write(ctx context.Context, s workload.Spec) (bool, error) {
	if err := e.call(ctx, "Write "+s.Name); err != nil {
		return false, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.foreign[s.Name] {
		return false, workload.ErrForeignFile
	}
	if file, ok := e.files[s.Name]; ok && string(file) == string(s.Quadlet) && slices.Equal(e.folders[s.Name], s.Folders()) && e.networks[s.Name] == networkOf(s) {
		return false, nil
	}
	if record, ok := e.logRecords[s.Name]; ok && record.MayMix(s) {
		record.Mixed = true
		e.logRecords[s.Name] = record
	} else if _, exists := e.files[s.Name]; !ok && exists {
		e.logRecords[s.Name] = workload.LogRecord{Mixed: true}
	}
	e.files[s.Name], e.folders[s.Name], e.namesSecret[s.Name] = slices.Clone(s.Quadlet), slices.Clone(s.Folders()), len(s.Secrets) > 0
	e.networks[s.Name] = networkOf(s)
	return true, nil
}

func (e *Engine) Remove(ctx context.Context, name string) error {
	if err := e.call(ctx, "Remove "+name); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.uninstall(name)
	delete(e.logs, name)
	delete(e.logRecords, name)
	return nil
}

func (e *Engine) Uninstall(ctx context.Context, name string) error {
	if err := e.call(ctx, "Uninstall "+name); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.uninstall(name)
	return nil
}

// uninstall takes away the container's file and unit. e.mu is held.
func (e *Engine) uninstall(name string) {
	delete(e.files, name)
	delete(e.folders, name)
	delete(e.namesSecret, name)
	delete(e.networks, name)
	delete(e.units, name)
}

// Stop leaves the unit inactive, if it is not, and the unit it was found
// or not as it was.
func (e *Engine) Stop(ctx context.Context, name string) error {
	if err := e.call(ctx, "Stop "+name); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if u, ok := e.units[name]; ok && u.Active != "inactive" {
		u.Active = "inactive"
		e.units[name] = u
	}
	return nil
}

// Reload makes the unit of each file that has none, inactive, but for the
// files Podman's generator makes no unit of (SetNoUnit): the unit an earlier
// file made, if there is one, stays, no more found. A unit no more found is
// found again once the generator makes it (ClearNoUnit), as it was left.
func (e *Engine) Reload(ctx context.Context) error {
	if err := e.call(ctx, "Reload"); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for name := range e.files {
		u, ok := e.units[name]
		_, noUnit := e.noUnit[name]
		switch {
		case noUnit:
			u.Found = false
			if ok {
				e.units[name] = u
			}
		case !ok:
			e.units[name] = workload.UnitState{Found: true, Active: "inactive"}
		case !u.Found:
			u.Found = true
			e.units[name] = u
		}
	}
	return nil
}

// Start leaves the unit active from the clock's time, or in the state
// SetStartsTo set for it, with its ActiveSince as it was. The container has
// new, empty log files.
func (e *Engine) Start(ctx context.Context, name string, restart bool, record *workload.LogRecord) error {
	call := "Start " + name
	if restart {
		call = "Restart " + name
	}
	if err := e.call(ctx, call); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	u, ok := e.units[name]
	if !ok {
		return fmt.Errorf("workloadtest: unit homestead-%s.service not found", name)
	}
	u.Active = cmp.Or(e.startsTo[name], "active")
	if u.Active == "active" {
		u.ActiveSince = e.clock.Now()
	}
	u.SystemdRestarts = 0
	e.units[name] = u
	if old, ok := e.logs[name]; ok {
		old.gone = true
	}
	e.logs[name] = e.newLogFiles()
	if record != nil {
		e.logRecords[name] = *record
	}
	return nil
}

// LogRecord isn't among the calls recorded.
func (e *Engine) LogRecord(name string) (*workload.LogRecord, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.logRecordErr != nil {
		return nil, e.logRecordErr
	}
	record, ok := e.logRecords[name]
	if !ok {
		return nil, nil
	}
	return &record, nil
}

// SetLogRecordError has LogRecord fail with err from now on, or no longer,
// if err is nil.
func (e *Engine) SetLogRecordError(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.logRecordErr = err
}

// DropLogRecord leaves the container's logs without a record, as a daemon
// that kept none left them.
func (e *Engine) DropLogRecord(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.logRecords, name)
}

// State returns the unit of the container name, which is inactive, and not
// found, if the machine has none, as systemd answers.
func (e *Engine) State(ctx context.Context, name string) (workload.UnitState, error) {
	if err := e.call(ctx, "State "+name); err != nil {
		return workload.UnitState{}, err
	}
	u := e.Unit(name)
	if u == (workload.UnitState{}) {
		u.Active = "inactive"
	}
	return u, nil
}

// FailedRun returns the lines SetFailedRun set for the container, or its
// error, SetFailedRunError, and notes the exit status it was given. A
// container that neither set is an error: the test met a read it did not
// expect.
func (e *Engine) FailedRun(ctx context.Context, name string, run workload.UnitState) ([]string, error) {
	if err := e.call(ctx, "FailedRun "+name); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	f, ok := e.failures[name]
	if !ok {
		return nil, fmt.Errorf("workloadtest: no failed run set for container %s", name)
	}
	f.status = run.ExitStatus
	e.failures[name] = f
	return slices.Clone(f.lines), f.err
}

// PortStart returns what SetPortStart set; 0 until then. It is the one call
// not recorded: it only reads, and the reconciler makes it on every pass.
func (e *Engine) PortStart(ctx context.Context) (uint16, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.portStart, e.portErr
}

// DevicesCheck is OK, and shows the names of shares, if there are any, unless
// SetFailingShares names one of them: then it fails, saying it can't open
// those. It is not recorded: it only reads.
func (e *Engine) DevicesCheck(ctx context.Context, shares []devices.Share) (doctor.Check, []string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var names, failing []string
	for _, s := range shares {
		names = append(names, s.Name)
		if slices.Contains(e.failingShares, s.Name) {
			failing = append(failing, s.Name)
		}
	}
	if failing != nil {
		return doctor.Check{Name: "Devices", Found: "can't open " + strings.Join(failing, ", "), Fix: doctor.FixCommand}, failing, true
	}
	return doctor.Check{Name: "Devices", OK: true, Found: strings.Join(names, ", ")}, nil, len(shares) > 0
}

// SetFailingShares makes DevicesCheck fail the shares named, from now on.
func (e *Engine) SetFailingShares(names ...string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failingShares = names
}

// Devices returns what SetDevices set; none until then. It is not recorded:
// it only reads.
func (e *Engine) Devices(ctx context.Context) ([]devices.Device, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.devices), nil
}

// StartStorageClient does nothing but its call: the fake runs no
// storage-client.
func (e *Engine) StartStorageClient(ctx context.Context) error {
	return e.call(ctx, "StartStorageClient")
}

// SetStorageClientOutdated sets what StorageClientOutdated answers until a
// restart.
func (e *Engine) SetStorageClientOutdated(outdated bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.storageOutdated = outdated
}

// StorageClientOutdated returns what SetStorageClientOutdated set. It is not
// recorded: it only reads.
func (e *Engine) StorageClientOutdated(context.Context) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.storageOutdated, nil
}

// RestartStorageClient does its call, after which the storage-client is not
// outdated unless it failed.
func (e *Engine) RestartStorageClient(ctx context.Context) error {
	err := e.call(ctx, "RestartStorageClient")
	if err == nil {
		e.SetStorageClientOutdated(false)
	}
	return err
}

// SyncSecrets makes the engine's secrets those of wanted, unless
// SetSecretsError set an error, which it returns, making nothing. It is not
// one of the calls Take returns: TakeSecretSyncs gives what each was given.
func (e *Engine) SyncSecrets(_ context.Context, wanted map[string]string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.secretSyncs = append(e.secretSyncs, maps.Clone(wanted))
	if e.secretsErr != nil {
		return e.secretsErr
	}
	e.secrets = maps.Clone(wanted)
	return nil
}

// Secrets returns the engine's secrets, as SyncSecrets made them: by Podman
// name, the secret each is for.
func (e *Engine) Secrets() map[string]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return maps.Clone(e.secrets)
}

// TakeSecretSyncs returns what each SyncSecrets since the last
// TakeSecretSyncs was given, in order.
func (e *Engine) TakeSecretSyncs() []map[string]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	syncs := e.secretSyncs
	e.secretSyncs = nil
	return syncs
}

// SetSecretsError makes SyncSecrets return err, making nothing, from now on;
// nil makes it work again.
func (e *Engine) SetSecretsError(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.secretsErr = err
}

// Refusals returns why the generator makes no unit of each file, as SetNoUnit
// set it when Refusals ran. Asking its answer for a container that SetNoUnit
// did not set panics: the test met a unit not found that it did not expect.
func (e *Engine) Refusals(ctx context.Context) (workload.Refusals, error) {
	if err := e.call(ctx, "Refusals"); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	whys := maps.Clone(e.noUnit)
	return func(name string) workload.Refusal {
		why, ok := whys[name]
		if !ok {
			panic("workloadtest: Refusals was asked for container " + name + ", which SetNoUnit did not set")
		}
		return why
	}, nil
}

// SetChecks makes Checks return checks from now on.
func (e *Engine) SetChecks(checks []doctor.Check) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.checks = slices.Clone(checks)
}

// Install gives the machine s's file, as Homestead wrote it, and u, its
// unit, unless u is the zero UnitState: what a machine that booted has of a
// container that ran before, or, with no unit, of one whose file was written
// and not yet made a unit. A u that is not Found but is active is a unit
// that runs from a file since refused. Its logs' record is s's.
func (e *Engine) Install(s workload.Spec, u workload.UnitState) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.files[s.Name], e.folders[s.Name], e.namesSecret[s.Name] = slices.Clone(s.Quadlet), slices.Clone(s.Folders()), len(s.Secrets) > 0
	e.networks[s.Name] = networkOf(s)
	if u != (workload.UnitState{}) {
		e.units[s.Name] = u
		e.logRecords[s.Name] = workload.LogRecord{Created: s.Created, Secrets: s.Secrets}
	}
}

// Update changes the unit of the container name, as systemd would.
func (e *Engine) Update(name string, change func(u *workload.UnitState)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	u := e.units[name]
	change(&u)
	e.units[name] = u
}

// SetForeign gives the machine a file by the name of the container name that
// Homestead did not write, which Write does not overwrite.
func (e *Engine) SetForeign(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.foreign[name] = true
}

// SetNoUnit makes Podman's generator make no unit of the file of the
// container name, from the next Reload on, and Refusals give why for it.
// why says whether the problem is the file's own or elsewhere; the fake
// makes no unit of this file alone either way.
func (e *Engine) SetNoUnit(name string, why workload.Refusal) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.noUnit[name] = why
}

// ClearNoUnit undoes SetNoUnit, as when the file, or the problem elsewhere,
// is fixed: from the next Reload on, Podman's generator makes the unit of
// the container's file again.
func (e *Engine) ClearNoUnit(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.noUnit, name)
}

// SetFailedRun makes FailedRun return lines for the container name.
func (e *Engine) SetFailedRun(name string, lines []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failures[name] = failedRun{lines: slices.Clone(lines)}
}

// SetFailedRunError makes FailedRun fail with err for the container name.
func (e *Engine) SetFailedRunError(name string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failures[name] = failedRun{err: err}
}

// FailedRunExitStatus returns the exit status FailedRun was last given for
// the container name.
func (e *Engine) FailedRunExitStatus(name string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.failures[name].status
}

// SetPortStartError makes PortStart fail with err from now on; nil ends it.
func (e *Engine) SetPortStartError(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.portErr = err
}

// SetPortStart makes PortStart return port from now on.
func (e *Engine) SetPortStart(port uint16) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.portStart = port
}

// SetDevices makes Devices return list from now on.
func (e *Engine) SetDevices(list []devices.Device) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.devices = slices.Clone(list)
}

// SetStartsTo makes a start leave the unit of the container name in the
// ActiveState active, from now on.
func (e *Engine) SetStartsTo(name, active string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.startsTo[name] = active
}

// During makes f run as call runs, from now on, with the call's context:
// f's error is the call's, and a call that f fails does nothing more. A nil
// f runs nothing again. call is named as Take names it; Checks runs nothing.
func (e *Engine) During(call string, f func(ctx context.Context) error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.during[call] = f
}

// Files returns the files Homestead wrote, by container.
func (e *Engine) Files() map[string][]byte {
	e.mu.Lock()
	defer e.mu.Unlock()
	files := make(map[string][]byte, len(e.files))
	for name, file := range e.files {
		files[name] = slices.Clone(file)
	}
	return files
}

// Unit returns the unit of the container name; Found is false if there is
// none.
func (e *Engine) Unit(name string) workload.UnitState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.units[name]
}

// Take returns the calls made since the last Take, in order.
func (e *Engine) Take() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	calls := e.calls
	e.calls = nil
	return calls
}

// Storage is a workload.Storage in memory: the state of each container's
// folders, as Set sets it, which Mount returns for each container of its list
// that has folders, or the error SetErr sets. It records each Mount: "Mount"
// and the names of its containers with folders, as "Mount a b". During may
// make a Mount do something more. It is safe to use
// from several goroutines at once.
type Storage struct {
	mu     sync.Mutex
	states map[string]workload.StorageState // by container
	err    error
	calls  []string
	during func(ctx context.Context) error
}

var _ workload.Storage = (*Storage)(nil)

// NewStorage returns a Storage that has no state set for any container.
func NewStorage() *Storage {
	return &Storage{states: map[string]workload.StorageState{}}
}

// Mount returns the state Set set for each container in list with folders that
// isn't stopped, once what During set has run; or SetErr's error. A container
// with folders that Set did not set panics: the test met folders it did not
// expect.
func (s *Storage) Mount(ctx context.Context, list []workload.Spec) (map[string]workload.StorageState, error) {
	var names []string
	for _, spec := range list {
		if len(spec.Folders()) > 0 && !spec.Stopped {
			names = append(names, spec.Name)
		}
	}
	s.mu.Lock()
	s.calls = append(s.calls, strings.Join(append([]string{"Mount"}, names...), " "))
	during := s.during
	s.mu.Unlock()
	if during != nil {
		if err := during(ctx); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	states := make(map[string]workload.StorageState, len(names))
	for _, name := range names {
		st, ok := s.states[name]
		if !ok {
			panic("workloadtest: Mount was given container " + name + ", whose folders Set did not set")
		}
		states[name] = st
	}
	return states, nil
}

// Set makes Mount return st for the container name from now on.
func (s *Storage) Set(name string, st workload.StorageState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.states[name] = st
}

// SetErr makes Mount fail with err from now on; nil ends it.
func (s *Storage) SetErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

// During makes f run as Mount runs, from now on, with its context: f's error
// is Mount's. A nil f runs nothing again.
func (s *Storage) During(f func(ctx context.Context) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.during = f
}

// Take returns the Mounts made since the last Take, in order.
func (s *Storage) Take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	calls := s.calls
	s.calls = nil
	return calls
}

// Values is a workload.SecretValues in memory: the values Set gives it, by
// secret. It records each lookup (Asked), and fails each while SetError
// says so. It is safe to use from several goroutines at once.
type Values struct {
	mu     sync.Mutex
	values map[string]value // by secret
	err    error            // each lookup fails with it, while set
	asked  []string         // the secrets looked up since the last Asked, in order
}

// value is a secret's value, and its value ID.
type value struct {
	value   []byte
	valueID string
}

var _ workload.SecretValues = (*Values)(nil)

// NewValues returns a Values that has no value.
func NewValues() *Values {
	return &Values{values: map[string]value{}}
}

// Value returns the value Set gave the secret name, and its value ID: the
// error SetError gave, while it is set, and an error for a secret Set gave
// no value.
func (v *Values) Value(_ context.Context, name string) ([]byte, string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.asked = append(v.asked, name)
	if v.err != nil {
		return nil, "", v.err
	}
	got, ok := v.values[name]
	if !ok {
		return nil, "", fmt.Errorf("workloadtest: no value of %s", name)
	}
	return slices.Clone(got.value), got.valueID, nil
}

// Set gives the secret name the value text, of value ID valueID, from now
// on.
func (v *Values) Set(name, text, valueID string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.values[name] = value{value: []byte(text), valueID: valueID}
}

// SetError has each lookup fail with err from now on, or none, if err is
// nil.
func (v *Values) SetError(err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.err = err
}

// Asked returns the secrets looked up since the last Asked, in order.
func (v *Values) Asked() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	asked := v.asked
	v.asked = nil
	return asked
}

// logFiles is a container's pair of log files, as a RunLog reads them.
type logFiles struct {
	id    int                  // no other pair's
	parts [][]workload.LogLine // what they hold, in order; a rollover, whose earlier lines are lost, begins each but the first
	gone  bool                 // a start has deleted them: only what a runLog has open is left
}

// newLogFiles is a new pair of log files. e.mu is held.
func (e *Engine) newLogFiles() *logFiles {
	e.logsMade++
	return &logFiles{id: e.logsMade}
}

// AppendLog adds lines to the log files the container name has now, giving
// it new ones if it has none.
func (e *Engine) AppendLog(name string, lines ...workload.LogLine) {
	e.mu.Lock()
	defer e.mu.Unlock()
	l, ok := e.logs[name]
	if !ok {
		l = e.newLogFiles()
		e.logs[name] = l
	}
	if len(l.parts) == 0 {
		l.parts = [][]workload.LogLine{nil}
	}
	last := len(l.parts) - 1
	l.parts[last] = append(l.parts[last], lines...)
}

// RollLog has Podman start the container's log over: a RunLog that reads on
// says that lines were skipped.
func (e *Engine) RollLog(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.logs[name].parts = append(e.logs[name].parts, nil)
}

// OpenLog opens the container's log files, which a start or AppendLog gave
// it. Without a rollover, a tail is of all their lines, Podman's first.
func (e *Engine) OpenLog(name string, tail int) (workload.RunLog, error) {
	if err := e.call(context.Background(), "OpenLog "+name); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	files, ok := e.logs[name]
	if !ok {
		return nil, fmt.Errorf("workloadtest: the logs of %s: %w", name, fs.ErrNotExist)
	}
	l := &runLog{e: e, name: name, files: files}
	defer func() { l.opened = l.part }()
	if tail < 0 {
		return l, nil
	}
	if l.part = max(0, len(files.parts)-1); l.part < len(files.parts) {
		l.next = len(files.parts[l.part])
		lines := podmanFirst(files.parts[l.part])
		l.tail = lines[max(0, len(lines)-tail):]
	}
	return l, nil
}

// ResumeLog opens the container's log files where a RunLog of them was at
// from.
func (e *Engine) ResumeLog(name string, from workload.LogPosition) (workload.RunLog, error) {
	if err := e.call(context.Background(), "ResumeLog "+name); err != nil {
		return nil, err
	}
	var id, part, next int
	if _, err := fmt.Sscanf(string(from), positionFormat, &id, &part, &next); err != nil {
		return nil, fmt.Errorf("workloadtest: the position %q: %w", from, err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	files, ok := e.logs[name]
	if !ok {
		return nil, fmt.Errorf("workloadtest: the logs of %s: %w", name, fs.ErrNotExist)
	}
	if files.id != id {
		return nil, workload.ErrOtherRun
	}
	l := &runLog{e: e, name: name, files: files, part: part, next: next}
	if last := len(files.parts) - 1; part < last {
		l.part, l.next, l.skipped = last, 0, true
	}
	l.opened = l.part
	return l, nil
}

// podmanFirst returns lines, Podman's before the container's.
func podmanFirst(lines []workload.LogLine) []workload.LogLine {
	return slices.SortedStableFunc(slices.Values(lines), func(a, b workload.LogLine) int {
		switch {
		case a.Podman == b.Podman:
			return 0
		case a.Podman:
			return -1
		}
		return 1
	})
}

// runLog reads files, those the container name of e had as it was opened.
type runLog struct {
	e          *Engine
	name       string
	files      *logFiles
	tail       []workload.LogLine // what the first Read gives
	part, next int                // the line to read next
	opened     int                // the newest part open, which is part, or the one to read after it
	skipped    bool               // lines are missing before it
}

// positionFormat is a position: the files' ID, and the part and line to read
// next.
const positionFormat = "%d/%d/%d"

func (l *runLog) Position() workload.LogPosition {
	l.e.mu.Lock()
	defer l.e.mu.Unlock()
	return workload.LogPosition(fmt.Sprintf(positionFormat, l.files.id, l.part, l.next))
}

func (l *runLog) Read(limit workload.LogLimit) (lines []workload.LogLine, skipped bool, err error) {
	l.e.mu.Lock()
	defer l.e.mu.Unlock()
	if len(l.tail) > 0 {
		lines, l.tail = l.tail, nil
		return lines, false, nil
	}
	if l.part >= len(l.files.parts) {
		return nil, false, nil
	}
	skipped, l.skipped = l.skipped, false
	l.keepUp()
	if l.next == len(l.files.parts[l.part]) && l.part < l.opened {
		l.part, l.next, skipped = l.opened, 0, true
	}
	bytes := 0
	for _, line := range l.files.parts[l.part][l.next:] {
		if _, full := limit.Less(len(lines), bytes); full {
			break
		}
		lines, bytes = append(lines, line), bytes+len(line.Text)
	}
	l.next += len(lines)
	return podmanFirst(lines), skipped, nil
}

func (l *runLog) KeepUp() error {
	l.e.mu.Lock()
	defer l.e.mu.Unlock()
	l.keepUp()
	return nil
}

// keepUp is KeepUp. e.mu is held.
func (l *runLog) keepUp() {
	if !l.files.gone {
		l.opened = max(l.opened, len(l.files.parts)-1)
	}
}

func (l *runLog) Replaced() (bool, error) {
	if err := l.e.call(context.Background(), "Replaced "+l.name); err != nil {
		return false, err
	}
	l.e.mu.Lock()
	defer l.e.mu.Unlock()
	now, ok := l.e.logs[l.name]
	return ok && now != l.files, nil
}

func (l *runLog) Close() error { return nil }

// NoWeb is the WebProbe of a node whose containers serve no web pages.
func NoWeb(context.Context, quadlet.WebTarget, string, bool) bool { return false }
