package podman

import (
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
	"time"

	"github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/workload"
)

const (
	// jobMode "replace" queues a job over any queued one for the unit.
	jobMode = "replace"

	noSuchUnit = "org.freedesktop.systemd1.NoSuchUnit"

	versionTimeout = 10 * time.Second

	// userGeneratorPath is Podman's quadlet generator for a user's manager.
	userGeneratorPath = "/usr/lib/systemd/user-generators/podman-user-generator"
	// dryRunTimeout bounds the generator's dry run.
	dryRunTimeout = 30 * time.Second

	// systemQuadletDir is where Podman's generator looks for system
	// containers: where a node that ran Homestead as root has its files.
	systemQuadletDir = "/etc/containers/systemd"

	// portStartPath says the lowest port a process without root may listen on.
	portStartPath = "/proc/sys/net/ipv4/ip_unprivileged_port_start"

	systemdFix = "sudo homestead install; Debian and Ubuntu also need dbus-user-session"
)

// systemd is the part of go-systemd's *dbus.Conn that the engine uses, so
// that tests need no bus.
type systemd interface {
	GetManagerPropertyContext(ctx context.Context, prop string) (string, error)
	GetUnitPropertyContext(ctx context.Context, unit, prop string) (*dbus.Property, error)
	GetUnitTypePropertyContext(ctx context.Context, unit, unitType, prop string) (*dbus.Property, error)
	StartUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error)
	RestartUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error)
	StopUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error)
	ResetFailedUnitContext(ctx context.Context, name string) error
	ReloadContext(ctx context.Context) error
	Close()
}

// scope is one systemd manager and the quadlet files it makes units of: the
// homestead account's, which runs the containers, or the system's, which ran
// them before Homestead ran without root.
type scope struct {
	dir string // where the quadlet files are
	// connect opens a connection to the scope's manager. A connection is made
	// for each call that needs one, so a systemd that restarts is no problem.
	connect       func(ctx context.Context) (systemd, error)
	generatorPath string   // Podman's quadlet generator for the scope
	generatorArgs []string // its arguments: --dryrun, and --user for the account's
	logDir        string   // where the container logs are; "" where there are none
}

// userScope is the scope of the homestead account, whose home is dataDir. Its
// manager is reached by the session bus address that its unit sets.
func userScope(dataDir string) scope {
	return scope{
		dir: filepath.Join(dataDir, ".config", "containers", "systemd"),
		connect: func(ctx context.Context) (systemd, error) {
			return dbus.NewUserConnectionContext(ctx)
		},
		generatorPath: userGeneratorPath,
		generatorArgs: []string{"--user", "--dryrun"},
		logDir:        logDir(dataDir),
	}
}

// systemScope is the scope of the system manager, for removing the containers
// a node ran as root.
func systemScope() scope {
	return scope{
		dir: systemQuadletDir,
		connect: func(ctx context.Context) (systemd, error) {
			return dbus.NewSystemConnectionContext(ctx)
		},
	}
}

// engine is Podman with systemd on this node, in the user scope.
type engine struct {
	scope
	dataDir    string // the homestead account's home
	podmanPath string // the podman command

	// root is the prefix of the system files the checks read: "" on a node, a
	// temporary directory in a test.
	root       string
	euid       int    // the effective user ID of this process
	account    string // the user name of this process: the homestead account
	accountUID string // its numeric user ID, which /etc/subuid and /etc/subgid may use in place of the name
	// run runs a command and returns what it wrote to stdout and stderr.
	run func(ctx context.Context, name string, args ...string) ([]byte, error)
	// lookPath finds a command on the path, as exec.LookPath.
	lookPath func(file string) (string, error)
}

// New returns the engine for this OS: Podman with systemd, in the manager of
// the homestead account whose home is dataDir, which connects to its bus on
// each call that needs it. It is an error if dataDir is not an absolute,
// clean path of letters, digits, "/", ".", "_" and "-".
func New(dataDir string) (workload.Engine, error) {
	if err := validateDataDir(dataDir); err != nil {
		return nil, err
	}
	u, err := user.Current()
	if err != nil {
		return nil, fmt.Errorf("find the user this process runs as: %w", err)
	}
	e := newEngine(dataDir)
	e.account, e.accountUID = u.Username, u.Uid
	return e, nil
}

func newEngine(dataDir string) *engine {
	return &engine{
		scope:      userScope(dataDir),
		dataDir:    dataDir,
		podmanPath: "podman",
		euid:       os.Geteuid(),
		run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).CombinedOutput()
		},
		lookPath: exec.LookPath,
	}
}

// RemoveSystemContainers stops the containers that Homestead ran as root, in
// the system manager, and removes their files: install's move to the
// homestead account. It returns their names.
func RemoveSystemContainers(ctx context.Context) ([]string, error) {
	return removeSystemContainers(ctx, systemScope())
}

// removeSystemContainers stops each unit of the files that Homestead wrote in
// s's directory, removes the files, and reloads, as far as there are any. It
// goes on past a container it cannot remove, and returns every error, joined,
// with the names of the containers removed.
func removeSystemContainers(ctx context.Context, s scope) ([]string, error) {
	names, err := installed(s.dir)
	if err != nil || len(names) == 0 {
		return nil, err
	}
	var removed []string
	var errs []error
	for _, name := range names {
		if err := s.remove(ctx, name); err != nil {
			errs = append(errs, fmt.Errorf("remove container %s: %w", name, err))
			continue
		}
		removed = append(removed, name)
	}
	if err := s.Reload(ctx); err != nil {
		errs = append(errs, err)
	}
	return removed, errors.Join(errs...)
}

// withSystemd runs fn on a connection to systemd, and closes it.
func (e scope) withSystemd(ctx context.Context, fn func(systemd) error) error {
	c, err := e.connect(ctx)
	if err != nil {
		return fmt.Errorf("connect to systemd: %w", err)
	}
	defer c.Close()
	return fn(c)
}

func unitName(name string) string { return filePrefix + name + ".service" }

func (e *engine) Checks(ctx context.Context) []doctor.Check {
	return []doctor.Check{
		e.accountCheck(),
		e.lingerCheck(),
		e.podmanCheck(ctx),
		e.systemdCheck(ctx),
		e.userNamespacesCheck(ctx),
	}
}

func (e *engine) podmanCheck(ctx context.Context) doctor.Check {
	ctx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	out, runErr := exec.CommandContext(ctx, e.podmanPath, "--version").Output()
	// A node without an os-release is "elsewhere", which gets the general
	// fix; one whose os-release cannot be read says why.
	osRelease, err := os.ReadFile(e.rootPath("/etc/os-release"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		c := podmanCheck(string(out), runErr, nil)
		if !c.OK && c.Found == "not installed" {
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
		c.Found = err.Error()
		c.Fix = systemdFix
		return c
	}
	c.OK = true
	c.Found = strings.Trim(version, `"`) // go-systemd quotes a string property
	return c
}

func (e scope) Installed(ctx context.Context) ([]string, error) {
	return installed(e.dir)
}

// Write writes the container's file, with the engine's keys (render), once
// the definition passes the allowlist. One that does not is refused: the
// container's earlier file is removed, as Remove does, so that it does not go
// on running a definition the node would now refuse.
func (e *engine) Write(ctx context.Context, s workload.Spec) (bool, error) {
	if err := quadlet.Allow(s.Quadlet, e.dataDir); err != nil {
		refused := fmt.Errorf("refused on this node: %w", err)
		if rerr := e.Remove(ctx, s.Name); rerr != nil {
			return false, errors.Join(refused, rerr)
		}
		return false, refused
	}
	if err := os.MkdirAll(e.logDir, 0o700); err != nil {
		return false, fmt.Errorf("create %s: %w", e.logDir, err)
	}
	return writeFile(e.dir, s.Name, render(s.Quadlet, s.Name, e.dataDir))
}

// Remove stops the container's unit, deletes its file and its two log files.
func (e *engine) Remove(ctx context.Context, name string) error {
	if err := e.remove(ctx, name); err != nil {
		return err
	}
	for _, path := range []string{runLogPath(e.logDir, name), containerLogPath(e.logDir, name)} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", filepath.Base(path), err)
		}
	}
	return nil
}

// remove stops the container's unit and deletes its file, if Homestead wrote
// it.
func (e scope) remove(ctx context.Context, name string) error {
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
// changed file, or after the file is gone.
func (e scope) Stop(ctx context.Context, name string) error {
	st, err := e.State(ctx, name)
	if err != nil {
		return err
	}
	if st.Active == "inactive" {
		return nil
	}
	return e.stop(ctx, name)
}

// stop stops the container's unit, waits for the job to end, and then
// resets the unit's failed state, if it has one: stopping a failed unit
// leaves it failed, and systemd would go on listing it as failed, and itself
// as degraded, once its file is gone. A unit that the stop left inactive,
// and that nothing refers to, as a quadlet's without [Install], systemd
// unloads at once: it has no failed state to reset.
func (e scope) stop(ctx context.Context, name string) error {
	unit := unitName(name)
	return e.withSystemd(ctx, func(s systemd) error {
		ch := make(chan string, 1)
		if _, err := s.StopUnitContext(ctx, unit, jobMode, ch); err != nil {
			return fmt.Errorf("stop %s: %w", unit, err)
		}
		select {
		case result := <-ch:
			if result != "done" {
				return fmt.Errorf("stop %s: systemd's job ended %q", unit, result)
			}
		case <-ctx.Done():
			return fmt.Errorf("stop %s: %w", unit, ctx.Err())
		}
		if err := s.ResetFailedUnitContext(ctx, unit); err != nil && !isNoSuchUnit(err) {
			return fmt.Errorf("reset the failed state of %s: %w", unit, err)
		}
		return nil
	})
}

func (e scope) Reload(ctx context.Context) error {
	return e.withSystemd(ctx, func(s systemd) error {
		if err := s.ReloadContext(ctx); err != nil {
			return fmt.Errorf("reload systemd: %w", err)
		}
		return nil
	})
}

// Start empties the container's two logs, so that what they hold is of this
// run alone (conmon appends to the container's log), then starts the unit, or
// restarts it if restart is true.
func (e *engine) Start(ctx context.Context, name string, restart bool) error {
	if err := os.MkdirAll(e.logDir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", e.logDir, err)
	}
	for _, path := range []string{runLogPath(e.logDir, name), containerLogPath(e.logDir, name)} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			return fmt.Errorf("empty %s: %w", filepath.Base(path), err)
		}
	}
	return e.withSystemd(ctx, func(s systemd) error {
		verb, job := "start", s.StartUnitContext
		if restart {
			verb, job = "restart", s.RestartUnitContext
		}
		// No channel: the job's result is not waited for, since an image may
		// download for minutes. State says how it goes.
		if _, err := job(ctx, unitName(name), jobMode, nil); err != nil {
			return fmt.Errorf("%s %s: %w", verb, unitName(name), err)
		}
		return nil
	})
}

func (e scope) State(ctx context.Context, name string) (workload.UnitState, error) {
	var st workload.UnitState
	err := e.withSystemd(ctx, func(s systemd) (err error) {
		st, err = unitState(ctx, s, unitName(name))
		return err
	})
	return st, err
}

// unitState reads a unit. LoadState, ActiveState, ActiveEnterTimestamp and
// InvocationID are of systemd's Unit interface; Result, NRestarts and ExecMainStatus are of its Service
// interface. A unit that systemd has none of is inactive. A unit with no
// file, as after the generator refused a changed one, may still run: only
// its ActiveState is read, since it has no Service interface.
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
	return st, nil
}

// FailedRun reads the logs of the container's last run, by the exit status of
// its unit (spec §5.11).
func (e *engine) FailedRun(ctx context.Context, name string, exitStatus int) ([]string, error) {
	lines, err := failedRun(e.logDir, name, exitStatus)
	if err != nil {
		return nil, fmt.Errorf("read why %s failed: %w", unitName(name), err)
	}
	return lines, nil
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
