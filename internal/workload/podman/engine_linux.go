package podman

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"
	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/hostfolder"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/workload"
)

const (
	// jobMode "replace" queues a job over any queued one for the unit.
	jobMode = "replace"

	noSuchUnit = "org.freedesktop.systemd1.NoSuchUnit"

	// userGeneratorPath is Podman's quadlet generator for a user's manager.
	userGeneratorPath = "/usr/lib/systemd/user-generators/podman-user-generator"
	// dryRunTimeout bounds the generator's dry run.
	dryRunTimeout = 30 * time.Second

	// portStartPath says the lowest port a process without root may listen on.
	portStartPath = "/proc/sys/net/ipv4/ip_unprivileged_port_start"
)

// systemd is the part of go-systemd's *dbus.Conn that the engine uses, so
// that tests need no bus.
type systemd interface {
	GetManagerPropertyContext(ctx context.Context, prop string) (string, error)
	GetUnitPropertyContext(ctx context.Context, unit, prop string) (*dbus.Property, error)
	GetUnitTypePropertyContext(ctx context.Context, unit, unitType, prop string) (*dbus.Property, error)
	StartUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error)
	StopUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error)
	ResetFailedUnitContext(ctx context.Context, name string) error
	ReloadContext(ctx context.Context) error
	Close()
}

// engine is Podman with systemd on this node, in the manager of the homestead
// account.
type engine struct {
	dir string // where the quadlet files are: the account's
	// connect opens a connection to the account's manager, by the session bus
	// address that its unit sets. A connection is made for each call that
	// needs one, so a systemd that restarts is no problem.
	connect       func(ctx context.Context) (systemd, error)
	generatorPath string   // Podman's quadlet generator for the account's manager
	generatorArgs []string // its arguments: --user --dryrun
	logDir        string   // where the container logs are

	dataDir    string // the homestead account's home
	runDir     string // the run directory, of the storage-client's mount points (nodefiles.RunDir)
	podmanPath string // the podman command
	binary     string // this program, symlinks resolved, which the units and Podman run

	// root is the prefix of the system files the checks read: "" on a node, a
	// temporary directory in a test.
	root string
	sys  fs.FS // the files under root, which the devices are read from
	// acl reads a device node's access ACL, as devices.ReadACL does.
	acl func(path string) ([]byte, error)
	// h is the device group's ID in the account's namespace, as the User
	// namespaces check last found it; 0 when the namespace doesn't map it.
	h          atomic.Uint32
	euid       int    // the effective user ID of this process
	account    string // the user name of this process: the homestead account
	accountUID string // its numeric user ID, which /etc/subuid and /etc/subgid may use in place of the name
	// run runs a command, with stdin as its standard input, none if nil, and
	// returns what it wrote to stdout and stderr.
	run func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)
	// lookPath finds a command on the path, as exec.LookPath.
	lookPath func(file string) (string, error)
	// versionLimit and namespacesLimit bound the commands of the Podman and
	// User namespaces checks: versionTimeout and namespacesTimeout, but in
	// tests.
	versionLimit, namespacesLimit time.Duration
}

// New returns the engine for this OS: Podman with systemd, in the manager of
// the homestead account whose home is dataDir, which connects to its bus on
// each call that needs it. The run directory is in the account's runtime
// folder, $XDG_RUNTIME_DIR, which the daemon's unit sets, as rootless Podman
// needs it. It is an error if XDG_RUNTIME_DIR is not set, if it or dataDir
// is not an absolute, clean path of letters, digits, "/", ".", "_" and "-",
// or if this program can't be found, or its path is not such a path
// (unitProgram): units and the lookup of secrets run it.
func New(dataDir string) (workload.Engine, error) {
	if err := validateDataDir(dataDir); err != nil {
		return nil, err
	}
	runtime := os.Getenv("XDG_RUNTIME_DIR")
	if runtime == "" {
		return nil, errors.New("XDG_RUNTIME_DIR is not set: the daemon's unit sets it: " + doctor.InstallCommand)
	}
	if err := checkUnitPath("XDG_RUNTIME_DIR", runtime); err != nil {
		return nil, err
	}
	u, err := user.Current()
	if err != nil {
		return nil, fmt.Errorf("find the user this process runs as: %w", err)
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find this program: %w", err)
	}
	binary, err := unitProgram(executable)
	if err != nil {
		return nil, err
	}
	e := newEngine(dataDir, nodefiles.RunDir(runtime))
	e.account, e.accountUID, e.binary = u.Username, u.Uid, binary
	return e, nil
}

func newEngine(dataDir, runDir string) *engine {
	return &engine{
		dir: filepath.Join(dataDir, ".config", "containers", "systemd"),
		connect: func(ctx context.Context) (systemd, error) {
			return dbus.NewUserConnectionContext(ctx)
		},
		generatorPath: userGeneratorPath,
		generatorArgs: []string{"--user", "--dryrun"},
		logDir:        logDir(dataDir),
		dataDir:       dataDir,
		runDir:        runDir,
		podmanPath:    "podman",
		sys:           os.DirFS("/"),
		acl:           devices.ReadACL,
		euid:          os.Geteuid(),
		run: func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
			cmd := exec.CommandContext(ctx, name, args...)
			if stdin != nil {
				cmd.Stdin = bytes.NewReader(stdin)
			}
			return cmd.CombinedOutput()
		},
		lookPath:        exec.LookPath,
		versionLimit:    versionTimeout,
		namespacesLimit: namespacesTimeout,
	}
}

// withSystemd runs fn on a connection to systemd, and closes it.
func (e *engine) withSystemd(ctx context.Context, fn func(systemd) error) error {
	c, err := e.connect(ctx)
	if err != nil {
		return fmt.Errorf("connect to systemd: %w", err)
	}
	defer c.Close()
	return fn(c)
}

// PullClusterImagesFrom writes the account's registry file for addr
// (mapClusterRegistry).
func (e *engine) PullClusterImagesFrom(addr string) error {
	if _, err := mapClusterRegistry(e.dataDir, addr); err != nil {
		return fmt.Errorf("have the account's Podman pull the cluster's images from this node: %w", err)
	}
	return nil
}

func (e *engine) Checks(ctx context.Context) []doctor.Check {
	podman := e.podmanCheck(ctx)
	checks := []doctor.Check{
		e.accountCheck(),
		e.startsAtBootCheck(),
		podman,
		e.systemdCheck(ctx),
	}
	// Podman makes the namespaces: without it, its own check says all.
	if podman.Found != notInstalled {
		checks = append(checks, e.userNamespacesCheck(ctx))
	}
	return checks
}

func (e *engine) podmanCheck(ctx context.Context) doctor.Check {
	ctx, cancel := withLimit(ctx, e.versionLimit)
	defer cancel()
	out, runErr := exec.CommandContext(ctx, e.podmanPath, "--version").Output()
	runErr = endOf(ctx, runErr)
	// A node without an os-release is "elsewhere", which gets the general
	// fix; one whose os-release cannot be read says why.
	osRelease, err := os.ReadFile(e.rootPath("/etc/os-release"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		c := podmanCheck(string(out), runErr, nil)
		if !c.OK && c.Found == notInstalled {
			c.Fix += "; the node's OS is unknown, as " + err.Error()
		}
		return c
	}
	return podmanCheck(string(out), runErr, osRelease)
}

func (e *engine) systemdCheck(ctx context.Context) doctor.Check {
	c := doctor.Check{Name: "systemd"}
	var version string
	err := e.withSystemd(ctx, func(s systemd) (err error) {
		version, err = s.GetManagerPropertyContext(ctx, "Version")
		return err
	})
	if err != nil {
		// Install sets up the account's manager; its bus comes from a
		// package, which install does not add.
		c.Found = err.Error() + "; Debian and Ubuntu need dbus-user-session"
		c.Fix = doctor.InstallCommand
		return c
	}
	c.OK = true
	c.Found = strings.Trim(version, `"`) // go-systemd quotes a string property
	return c
}

func (e *engine) Installed(ctx context.Context) ([]string, error) {
	return installed(e.dir)
}

func (e *engine) Needs(ctx context.Context, name string) (workload.Needs, error) {
	return fileNeeds(e.dir, name)
}

// Write writes the container's file, with the engine's keys (render), once
// the definition passes the allowlist, with its bind sources checked on this
// host (quadlet.AllowResolved, hostfolder.Check) against the
// directories where Homestead keeps its own files (nodefiles.OwnDirs), and
// its devices are here for it (deviceLines). One that does not is refused:
// its unit stops and its earlier file is removed, so that it does not go on
// running a definition the node would now refuse, or with a device that
// isn't there. A definition refused loses its logs too, as Remove does; one
// whose device isn't here keeps them, which say what it did before the
// device went. Before a file changes, the record of the logs is marked if it
// should be (mixLogs).
func (e *engine) Write(ctx context.Context, s workload.Spec) (bool, error) {
	own := nodefiles.OwnDirs(e.dataDir)
	err := quadlet.Allow(s.Quadlet, own...)
	if err == nil {
		err = quadlet.AllowResolved(s.Quadlet, func(path string) error { return hostfolder.Check(path, own) })
	}
	if err != nil {
		return false, refuse(fmt.Errorf("refused on this node: %w", err), e.Remove(ctx, s.Name))
	}
	h := e.h.Load()
	var devs []string
	if len(s.Devices) > 0 {
		var refusal, err error
		if devs, refusal, err = e.deviceLines(s.Devices, h); err != nil {
			return false, err
		}
		if refusal != nil {
			return false, refuse(refusal, e.Uninstall(ctx, s.Name))
		}
	}
	if err := os.MkdirAll(e.logDir, 0o700); err != nil {
		return false, fmt.Errorf("create %s: %w", e.logDir, err)
	}
	return writeContainer(e.dir, e.logDir, s, render(s, e.binary, e.dataDir, e.runDir, devs, h))
}

// refuse returns why Write refuses a container, refusal, once its unit is
// stopped and its file removed, with removeErr, the error of that, if it
// failed.
func refuse(refusal, removeErr error) error {
	if removeErr != nil {
		return errors.Join(refusal, removeErr)
	}
	return refusal
}

// shareVerdict is how one share stands on this host: its device, if found,
// and what the device group lacks to open it. find is why it has no device.
type shareVerdict struct {
	device devices.Device
	find   error
	lack   devices.Lack
}

// judge reads the host and gives the verdict on each of shares, in order. It
// is the one place that decides whether a share's device is here and open
// (deviceLines, DevicesCheck). err is a failure to read the host.
func (e *engine) judge(shares []devices.Share) ([]shareVerdict, error) {
	list, err := devices.Read(e.sys)
	if err != nil {
		return nil, err
	}
	host, err := devices.ReadHost(e.sys, e.acl)
	if err != nil {
		return nil, err
	}
	verdicts := make([]shareVerdict, len(shares))
	for i, s := range shares {
		v := &verdicts[i]
		if v.device, v.find = s.Find(list); v.find != nil {
			continue
		}
		if v.lack, err = host.Lacks(v.device); err != nil {
			return nil, err
		}
	}
	return verdicts, nil
}

// deviceLines returns the AddDevice= values that give a container the devices
// of shares, as they are on this host now, where the account's namespace maps
// the device group at h. refusal is why the node refuses the container
// instead: the namespace doesn't map the group, or a share's device isn't
// here, matches twice, can't be shared, or doesn't let the group open it. err
// is a failure to read the host.
func (e *engine) deviceLines(shares []devices.Share, h uint32) (lines []string, refusal, err error) {
	if h == 0 {
		return nil, errors.New("no device group here: " + doctor.InstallCommand), nil
	}
	verdicts, err := e.judge(shares)
	if err != nil {
		return nil, nil, err
	}
	for i, s := range shares {
		v := verdicts[i]
		switch {
		case errors.Is(v.find, devices.ErrAbsent):
			return nil, fmt.Errorf("waiting for the device %s", s.Name), nil
		case v.find != nil:
			return nil, v.find, nil
		case !v.lack.None():
			return nil, fmt.Errorf("can't open %s: %s", s.Name, doctor.FixCommand), nil
		}
		lines = append(lines, devices.Lines(s, v.device)...)
	}
	return lines, nil, nil
}

// DevicesCheck is the Doctor's check of the devices that shares name, which
// the node's containers use: it is shown only if there are some. It reaches
// deviceLines' verdict on each, so that it fails when a container would be
// refused. Found says the first that applies: no device group is mapped; a
// device the group can't open, with the fix; a device not here; any other
// refusal; a host that can't be read. failing names the shares that fail, in
// order: all of them, if the host has no device group or can't be read.
func (e *engine) DevicesCheck(ctx context.Context, shares []devices.Share) (c doctor.Check, failing []string, shown bool) {
	if len(shares) == 0 {
		return doctor.Check{}, nil, false
	}
	c = doctor.Check{Name: "Devices"}
	if e.h.Load() == 0 {
		c.Found, c.Fix = "no device group", doctor.InstallCommand
		return c, shareNames(shares), true
	}
	verdicts, err := e.judge(shares)
	if err != nil {
		c.Found = err.Error()
		return c, shareNames(shares), true
	}
	var closed, absent []string
	var other error
	for i, s := range shares {
		v := verdicts[i]
		switch {
		case errors.Is(v.find, devices.ErrAbsent):
			absent = append(absent, s.Name)
		case v.find != nil:
			other = cmp.Or(other, v.find)
		case !v.lack.None():
			closed = append(closed, s.Name)
		default:
			continue
		}
		failing = append(failing, s.Name)
	}
	switch {
	case len(closed) > 0:
		c.Found, c.Fix = "can't open "+strings.Join(closed, ", "), doctor.FixCommand
	case len(absent) > 0:
		c.Found = strings.Join(absent, ", ") + " missing"
	case other != nil:
		c.Found = other.Error()
	default:
		c.OK = true
		c.Found = strings.Join(shareNames(shares), ", ")
	}
	return c, failing, true
}

func shareNames(shares []devices.Share) []string {
	names := make([]string, len(shares))
	for i, s := range shares {
		names[i] = s.Name
	}
	return names
}

// Remove stops the container's unit, deletes its file and its two log files,
// and then their record.
func (e *engine) Remove(ctx context.Context, name string) error {
	if err := e.Uninstall(ctx, name); err != nil {
		return err
	}
	for _, path := range []string{runLogPath(e.logDir, name), containerLogPath(e.logDir, name), logRecordPath(e.logDir, name)} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", filepath.Base(path), err)
		}
	}
	return nil
}

// Uninstall stops the container's unit and deletes its file, if Homestead
// wrote it.
func (e *engine) Uninstall(ctx context.Context, name string) error {
	if _, err := ownFile(filepath.Join(e.dir, fileName(name))); err != nil {
		return err // not Homestead's: its unit is not either
	}
	if err := e.Stop(ctx, name); err != nil {
		return err
	}
	return removeFile(e.dir, name)
}

// Stop stops the container's unit if it is not inactive, whether or not a
// file made it: systemd keeps running a unit after the generator refuses a
// changed file, or after the file is gone. Once the unit is inactive, it
// deletes the container's secret files (removeSecretFiles).
func (e *engine) Stop(ctx context.Context, name string) error {
	st, err := e.State(ctx, name)
	if err != nil {
		return err
	}
	if st.Active != "inactive" {
		if err := e.stop(ctx, name); err != nil {
			return err
		}
	}
	return e.removeSecretFiles(name)
}

// removeSecretFiles deletes the container's folder of secret files, in RAM.
// systemd deletes it as the unit stops only if the definition it has loaded
// by then names it (RuntimeDirectory=): not once a reload has given the unit
// a file with no secret files, or none. A running container's binds of the
// files stay good.
func (e *engine) removeSecretFiles(name string) error {
	if err := os.RemoveAll(nodefiles.SecretsDir(e.runDir, name)); err != nil {
		return fmt.Errorf("delete the secret files of %s: %w", name, err)
	}
	return nil
}

// stop stops the container's unit, waits for the job to end, and then
// resets the unit's failed state, if it has one: stopping a failed unit
// leaves it failed, and systemd would go on listing it as failed, and itself
// as degraded, once its file is gone. A unit that the stop left inactive,
// and that nothing refers to, as a quadlet's without [Install], systemd
// unloads at once: it has no failed state to reset.
func (e *engine) stop(ctx context.Context, name string) error {
	unit := unitName(name)
	return e.withSystemd(ctx, func(s systemd) error {
		if err := runJob(ctx, "stop", s.StopUnitContext, unit); err != nil {
			return err
		}
		if err := s.ResetFailedUnitContext(ctx, unit); err != nil && !isNoSuchUnit(err) {
			return fmt.Errorf("reset the failed state of %s: %w", unit, err)
		}
		return nil
	})
}

// queueJob is a systemd call that queues a job on a unit, such as
// StartUnitContext: the job's result is sent on ch once it ends.
type queueJob func(ctx context.Context, name, mode string, ch chan<- string) (int, error)

// runJob has queue queue its job, named verb, on unit, and waits for the job
// to end: it is an error unless the job ends "done".
func runJob(ctx context.Context, verb string, queue queueJob, unit string) error {
	ch := make(chan string, 1)
	if _, err := queue(ctx, unit, jobMode, ch); err != nil {
		return fmt.Errorf("%s %s: %w", verb, unit, err)
	}
	select {
	case result := <-ch:
		if result != "done" {
			return fmt.Errorf("%s %s: systemd's job ended %q", verb, unit, result)
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%s %s: %w", verb, unit, ctx.Err())
	}
}

func (e *engine) Reload(ctx context.Context) error {
	return e.withSystemd(ctx, func(s systemd) error {
		if err := s.ReloadContext(ctx); err != nil {
			return fmt.Errorf("reload systemd: %w", err)
		}
		return nil
	})
}

// Start gives the container two new log files, and their record (newLogs),
// so that what they hold is of this run alone (conmon appends to the
// container's log), then starts the unit. If restart is true, it first stops
// the unit, and waits for that (Stop): conmon starts a full log over by
// renaming a new file onto its path, so an old one that still ran could put
// its lines in the new run's log. If the container's file names no folder of
// secret files, it deletes the one an earlier definition left
// (removeSecretFiles).
func (e *engine) Start(ctx context.Context, name string, restart bool, record *workload.LogRecord) error {
	file, err := readOwnFile(e.dir, name)
	if err != nil {
		return err
	}
	keeps, err := namesSecretFolder(file, name)
	if err != nil {
		return err
	}
	if restart {
		if err := e.Stop(ctx, name); err != nil {
			return fmt.Errorf("stop it, to start it again: %w", err)
		}
	}
	if !keeps {
		if err := e.removeSecretFiles(name); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(e.logDir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", e.logDir, err)
	}
	if err := newLogs(e.logDir, name, record); err != nil {
		return err
	}
	return e.withSystemd(ctx, func(s systemd) error {
		// No channel: the job's result is not waited for, since an image may
		// download for minutes. State says how it goes.
		if _, err := s.StartUnitContext(ctx, unitName(name), jobMode, nil); err != nil {
			return fmt.Errorf("start %s: %w", unitName(name), err)
		}
		return nil
	})
}

// StartStorageClient writes the storage-client's unit (storageUnit) in the
// account's unit directory, and reloads systemd if it changed. It starts the
// unit if it isn't loaded, or is inactive or failed, waiting for the job. A
// unit in another state, such as active or activating, is left as it is.
func (e *engine) StartStorageClient(ctx context.Context) error {
	changed, err := writeFileAt(filepath.Join(e.dataDir, ".config", "systemd", "user", storageUnitName), storageUnit(e.binary, e.dataDir, e.runDir))
	if err != nil {
		return fmt.Errorf("start the storage-client: %w", err)
	}
	return e.withSystemd(ctx, func(s systemd) error {
		if changed {
			if err := s.ReloadContext(ctx); err != nil {
				return fmt.Errorf("reload systemd: %w", err)
			}
		}
		active, err := storageClientState(ctx, s)
		if err != nil || (active != "inactive" && active != "failed") {
			return err
		}
		return runJob(ctx, "start", s.StartUnitContext, storageUnitName)
	})
}

// StorageClientOutdated reports whether the storage-client's unit is active,
// and its main process runs another program than this one, as after an
// update, when the program it ran is gone and /proc names it "(deleted)".
func (e *engine) StorageClientOutdated(ctx context.Context) (outdated bool, err error) {
	err = e.withSystemd(ctx, func(s systemd) error {
		active, err := storageClientState(ctx, s)
		if err != nil || active != "active" {
			return err
		}
		current, err := e.runsThisProgram(ctx, s)
		if err != nil {
			return err
		}
		outdated = !current
		return nil
	})
	return outdated, err
}

// RestartStorageClient stops the storage-client's unit, and starts it once it
// has stopped. A restart job would restart each container bound to the unit
// with it (render), and systemd would start the container as soon as the new
// client runs, before it has mounted anything. Each job is waited for: the
// client that answers on the socket is then the one that runs now.
func (e *engine) RestartStorageClient(ctx context.Context) error {
	return e.withSystemd(ctx, func(s systemd) error {
		if err := runJob(ctx, "stop", s.StopUnitContext, storageUnitName); err != nil {
			return err
		}
		return runJob(ctx, "start", s.StartUnitContext, storageUnitName)
	})
}

// storageClientState is the ActiveState of the storage-client's unit:
// "inactive" if systemd has no such unit.
func storageClientState(ctx context.Context, s systemd) (string, error) {
	active, err := property[string](ctx, s, storageUnitName, "Unit", "ActiveState")
	if isNoSuchUnit(err) {
		return "inactive", nil
	}
	return active, err
}

// runsThisProgram reports whether the storage-client's main process runs this
// program, by its /proc/<pid>/exe.
func (e *engine) runsThisProgram(ctx context.Context, s systemd) (bool, error) {
	pid, err := property[uint32](ctx, s, storageUnitName, "Service", "MainPID")
	if err != nil {
		return false, err
	}
	if pid == 0 {
		return false, fmt.Errorf("systemd says %s is active, with no main process", storageUnitName)
	}
	exe, err := os.Readlink(e.rootPath(fmt.Sprintf("/proc/%d/exe", pid)))
	if err != nil {
		return false, fmt.Errorf("read the program %s runs: %w", storageUnitName, err)
	}
	return exe == e.binary, nil
}

func (e *engine) State(ctx context.Context, name string) (workload.UnitState, error) {
	var st workload.UnitState
	err := e.withSystemd(ctx, func(s systemd) (err error) {
		st, err = unitState(ctx, s, unitName(name))
		return err
	})
	return st, err
}

// unitState reads a unit. LoadState, ActiveState, ActiveEnterTimestamp and
// InvocationID are of systemd's Unit interface; Result, NRestarts,
// ExecMainStatus and ExecMainStartTimestampMonotonic are of its Service
// interface. A unit that systemd has none
// of is inactive. A unit with no file, as after the generator refused a
// changed one, may still run: only its ActiveState is read, since it has no
// Service interface.
func unitState(ctx context.Context, s systemd, unit string) (workload.UnitState, error) {
	var st workload.UnitState
	load, err := property[string](ctx, s, unit, "Unit", "LoadState")
	if isNoSuchUnit(err) {
		st.Active = "inactive"
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if st.Active, err = property[string](ctx, s, unit, "Unit", "ActiveState"); err != nil {
		return st, err
	}
	if load == "not-found" {
		return st, nil
	}
	st.Found = true
	since, err := property[uint64](ctx, s, unit, "Unit", "ActiveEnterTimestamp")
	if err != nil {
		return st, err
	}
	if since != 0 {
		st.ActiveSince = time.UnixMicro(int64(since))
	}
	id, err := property[[]byte](ctx, s, unit, "Unit", "InvocationID")
	if err != nil {
		return st, err
	}
	st.InvocationID = hex.EncodeToString(id)
	if st.Result, err = property[string](ctx, s, unit, "Service", "Result"); err != nil {
		return st, err
	}
	restarts, err := property[uint32](ctx, s, unit, "Service", "NRestarts")
	if err != nil {
		return st, err
	}
	st.SystemdRestarts = int(restarts)
	status, err := property[int32](ctx, s, unit, "Service", "ExecMainStatus")
	if err != nil {
		return st, err
	}
	st.ExitStatus = int(status)
	// systemd resets the main process's status and times as each start
	// begins: a time says that it started in this run.
	started, err := property[uint64](ctx, s, unit, "Service", "ExecMainStartTimestampMonotonic")
	if err != nil {
		return st, err
	}
	st.MainStarted = started != 0
	return st, nil
}

// FailedRun reads the logs of the container's last run, as its unit says it
// went (spec §5.11).
func (e *engine) FailedRun(ctx context.Context, name string, run workload.UnitState) ([]string, error) {
	lines, err := failedRun(e.logDir, name, run)
	if err != nil {
		return nil, fmt.Errorf("read why %s failed: %w", unitName(name), err)
	}
	return lines, nil
}

// OpenLog opens the container's two logs.
func (e *engine) OpenLog(name string, tail int) (workload.RunLog, error) {
	l, err := openRunLog(e.logDir, name, tail)
	if err != nil {
		return nil, fmt.Errorf("open the logs of %s: %w", name, err)
	}
	return l, nil
}

// ResumeLog opens the container's two logs, to read on from from.
func (e *engine) ResumeLog(name string, from workload.LogPosition) (workload.RunLog, error) {
	l, err := resumeRunLog(e.logDir, name, from)
	if err != nil {
		return nil, fmt.Errorf("open the logs of %s where they were left: %w", name, err)
	}
	return l, nil
}

// LogRecord reads the record of the container's two logs.
func (e *engine) LogRecord(name string) (*workload.LogRecord, error) {
	return readLogRecord(e.logDir, name)
}

// PortStart reads the lowest port that a process without root may listen on.
func (e *engine) PortStart(ctx context.Context) (uint16, error) {
	text, err := os.ReadFile(portStartPath)
	if err != nil {
		return 0, fmt.Errorf("read the lowest unprivileged port: %w", err)
	}
	port, err := strconv.ParseUint(strings.TrimSpace(string(text)), 10, 16)
	if err != nil {
		return 0, fmt.Errorf("read the lowest unprivileged port from %s: %w", portStartPath, err)
	}
	return uint16(port), nil
}

// Devices reads the host's devices from sysfs.
func (e *engine) Devices(ctx context.Context) ([]devices.Device, error) {
	return devices.Read(e.sys)
}

// Refusals runs the generator's dry run once, and picks the reason for each
// container's file out of what it says (spec §6.12).
func (e *engine) Refusals(ctx context.Context) (workload.Refusals, error) {
	stderr, err := dryRun(ctx, e.generatorPath, e.generatorArgs, dryRunTimeout)
	if err != nil {
		return nil, err
	}
	return func(name string) workload.Refusal {
		file := fileName(name)
		return refusal(stderr, file, filepath.Join(e.dir, file))
	}, nil
}

// isNoSuchUnit says whether err is systemd's answer that it has no unit of
// that name loaded: it never loaded one, or it unloaded the unit, as it does
// one that is inactive and that nothing refers to.
func isNoSuchUnit(err error) bool {
	dbusErr, ok := errors.AsType[godbus.Error](err)
	return ok && dbusErr.Name == noSuchUnit
}

// property reads a property of a unit's interface, "Unit" or "Service",
// which must be a T.
func property[T any](ctx context.Context, s systemd, unit, iface, prop string) (T, error) {
	var zero T
	var p *dbus.Property
	var err error
	if iface == "Unit" {
		p, err = s.GetUnitPropertyContext(ctx, unit, prop)
	} else {
		p, err = s.GetUnitTypePropertyContext(ctx, unit, iface, prop)
	}
	if err != nil {
		return zero, fmt.Errorf("read %s of %s: %w", prop, unit, err)
	}
	v, ok := p.Value.Value().(T)
	if !ok {
		return zero, fmt.Errorf("read %s of %s: systemd gave a %T", prop, unit, p.Value.Value())
	}
	return v, nil
}
