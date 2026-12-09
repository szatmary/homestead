package podman

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/workload"
)

const (
	// jobMode "replace" queues a job over any queued one for the unit.
	jobMode = "replace"

	noSuchUnit = "org.freedesktop.systemd1.NoSuchUnit"

	versionTimeout = 10 * time.Second

	systemdFix = "containers need systemd as the init system, reachable on the system D-Bus"
)

// systemd is the part of go-systemd's *dbus.Conn that the engine uses, so
// that tests need no bus.
type systemd interface {
	GetManagerPropertyContext(ctx context.Context, prop string) (string, error)
	GetUnitPropertyContext(ctx context.Context, unit, prop string) (*dbus.Property, error)
	StartUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error)
	RestartUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error)
	StopUnitContext(ctx context.Context, name, mode string, ch chan<- string) (int, error)
	ReloadContext(ctx context.Context) error
	Close()
}

// engine is Podman with systemd on this node.
type engine struct {
	dir        string // where the quadlet files are
	podmanPath string // the podman command
	// connect opens a connection to systemd's manager. A connection is made
	// for each call that needs one, so a systemd that restarts is no problem.
	connect func(ctx context.Context) (systemd, error)
}

// New returns the engine for this OS: Podman with systemd, which connects to
// the system bus on each call that needs it.
func New(_ *slog.Logger) workload.Engine {
	return &engine{
		dir:        Dir,
		podmanPath: "podman",
		connect: func(ctx context.Context) (systemd, error) {
			return dbus.NewSystemConnectionContext(ctx)
		},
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

func unitName(name string) string { return filePrefix + name + ".service" }

func (e *engine) Checks(ctx context.Context) []doctor.Check {
	return []doctor.Check{e.podmanCheck(ctx), e.systemdCheck(ctx)}
}

func (e *engine) podmanCheck(ctx context.Context) doctor.Check {
	ctx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	out, runErr := exec.CommandContext(ctx, e.podmanPath, "--version").Output()
	// An os-release that cannot be read only makes the fix for a missing
	// Podman the general one.
	osRelease, _ := os.ReadFile("/etc/os-release")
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

func (e *engine) Installed(ctx context.Context) ([]string, error) {
	return installed(e.dir)
}

func (e *engine) Write(ctx context.Context, s workload.Spec) (bool, error) {
	return writeFile(e.dir, s.Name, render(s.Quadlet))
}

func (e *engine) Remove(ctx context.Context, name string) error {
	if _, err := ownFile(filepath.Join(e.dir, fileName(name))); err != nil {
		return err // not Homestead's: its unit is not either
	}
	st, err := e.State(ctx, name)
	if err != nil {
		return err
	}
	if st.Found {
		if err := e.stop(ctx, name); err != nil {
			return err
		}
	}
	return removeFile(e.dir, name)
}

// stop stops the container's unit, and waits for the job to end.
func (e *engine) stop(ctx context.Context, name string) error {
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
			return nil
		case <-ctx.Done():
			return fmt.Errorf("stop %s: %w", unit, ctx.Err())
		}
	})
}

func (e *engine) Reload(ctx context.Context) error {
	return e.withSystemd(ctx, func(s systemd) error {
		if err := s.ReloadContext(ctx); err != nil {
			return fmt.Errorf("reload systemd: %w", err)
		}
		return nil
	})
}

func (e *engine) Start(ctx context.Context, name string, restart bool) error {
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

func (e *engine) State(ctx context.Context, name string) (workload.UnitState, error) {
	var st workload.UnitState
	err := e.withSystemd(ctx, func(s systemd) error {
		unit := unitName(name)
		load, err := property[string](ctx, s, unit, "LoadState")
		var dbusErr godbus.Error
		if errors.As(err, &dbusErr) && dbusErr.Name == noSuchUnit {
			return nil // systemd never loaded a unit of this name
		}
		if err != nil {
			return err
		}
		if load == "not-found" {
			return nil
		}
		st.Found = true
		if st.Active, err = property[string](ctx, s, unit, "ActiveState"); err != nil {
			return err
		}
		if st.Result, err = property[string](ctx, s, unit, "Result"); err != nil {
			return err
		}
		since, err := property[uint64](ctx, s, unit, "ActiveEnterTimestamp")
		if err != nil {
			return err
		}
		if since != 0 {
			st.ActiveSince = time.UnixMicro(int64(since))
		}
		restarts, err := property[uint32](ctx, s, unit, "NRestarts")
		if err != nil {
			return err
		}
		st.SystemdRestarts = int(restarts)
		return nil
	})
	return st, err
}

// property reads a property of a unit, which must be a T.
func property[T any](ctx context.Context, s systemd, unit, prop string) (T, error) {
	var zero T
	p, err := s.GetUnitPropertyContext(ctx, unit, prop)
	if err != nil {
		return zero, fmt.Errorf("read %s of %s: %w", prop, unit, err)
	}
	v, ok := p.Value.Value().(T)
	if !ok {
		return zero, fmt.Errorf("read %s of %s: systemd gave a %T", prop, unit, p.Value.Value())
	}
	return v, nil
}
