package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/szatmary/homestead/internal/doctor"
)

// unitName is the systemd unit's name, and unitPath where systemd reads it.
const (
	unitName = "homestead.service"
	unitPath = "/etc/systemd/system/" + unitName
)

// HelperPath is where Install puts the fix helper, and where the daemon
// runs it from: a folder for programs that other programs run, which only
// root may change.
const HelperPath = "/usr/local/libexec/" + helperName

// fuseConfPath is FUSE's configuration, which lets a user who is not root
// mount for other users only with a line user_allow_other: the account's
// storage-client mounts the containers' folders, which their own users
// reach.
const fuseConfPath = "/etc/fuse.conf"

// rootGroup is root's group.
const rootGroup = "root"

// updateUnit is the systemd unit that homestead install runs in as
// homestead-fix updates Homestead.
const updateUnit = "homestead-update"

// updateLimit is how long that install may take before systemd ends it: an
// install that hangs would refuse every later update until a reboot
// (installRuns). It is longer than homestead-fix gives the install (its limit,
// 10 minutes), so that systemd ends only one that the helper no longer waits
// for.
const updateLimit = 15 * time.Minute

const (
	// managerPoll and managerWait are how often, and for how long, install
	// asks whether the account's systemd user manager runs.
	managerPoll = 500 * time.Millisecond
	managerWait = 30 * time.Second
)

// install sets up the homestead account, the device group, the account's
// data directory and linger, and lets the account mount FUSE for other users.
// Then, under the programs' lock, it writes the fix helper, from helper, in the
// account's group, and the unit; and then it restarts the service: the steps of
// Install on Linux. It holds the lock for none of what it waits for.
func install(ctx context.Context, h Host, binaryPath, helper, dataDir string) error {
	uid, err := ensureAccount(ctx, h, dataDir)
	if err != nil {
		return err
	}
	if err := ensureDeviceGroup(ctx, h, uid); err != nil {
		return err
	}
	if err := h.makeDirs(ctx, Account, dataDir); err != nil {
		return err
	}
	if err := h.run(ctx, "loginctl", "enable-linger", Account); err != nil {
		return err
	}
	if err := awaitManager(ctx, h, uid); err != nil {
		return err
	}
	if err := allowOtherFUSE(h); err != nil {
		return err
	}
	if err := h.ownPrograms(binaryPath, helper, func() error {
		if err := h.installHelper(ctx, Account, helper); err != nil {
			return err
		}
		return writeIfChanged(h.path(unitPath), systemdUnit(binaryPath, dataDir, uid), fileMode)
	}); err != nil {
		return err
	}
	// Also when the unit was right already: an install that was cut short may
	// have written it, and systemd not read it.
	if err := h.run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if err := h.run(ctx, "systemctl", "enable", unitName); err != nil {
		return err
	}
	return h.run(ctx, "systemctl", "restart", unitName)
}

// serviceBinary returns the program that the unit runs: the first word of its
// one ExecStart line, as Install writes it.
func (h Host) serviceBinary(context.Context) (string, error) {
	text, err := os.ReadFile(h.path(unitPath))
	if err != nil {
		return "", fmt.Errorf("service: read %s: %w", unitPath, err)
	}
	var runs []string
	for line := range strings.Lines(string(text)) {
		if command, ok := strings.CutPrefix(line, "ExecStart="); ok {
			program, _, _ := strings.Cut(strings.TrimSpace(command), " ")
			runs = append(runs, program)
		}
	}
	if len(runs) != 1 {
		return "", fmt.Errorf("service: %s has %d ExecStart lines, not one", unitPath, len(runs))
	}
	return runs[0], nil
}

// runInstall runs the homestead at program, with args, in a unit of its own,
// updateUnit, and waits for it. The daemon's unit has systemd's default
// KillMode, so restarting it kills all that runs in it: homestead-fix, which
// the daemon runs, and the systemd-run that waits. The install, a child of
// systemd's in another unit, goes on. Nor can the account hold it up there:
// homestead-fix runs in a control group that whoever started it may own, and
// freeze. systemd ends one that runs past updateLimit. What the install prints
// is in the journal. Its PATH is the helper's own, without systemd's
// /usr/local/sbin and /usr/local/bin.
func (h Host) runInstall(ctx context.Context, program string, args ...string) ([]byte, error) {
	out, err := h.Run(ctx, "systemd-run", append([]string{"--quiet", "--wait", "--collect", "--no-ask-password",
		"--unit=" + updateUnit, "--setenv=PATH=/usr/sbin:/usr/bin:/sbin:/bin",
		"--property=RuntimeMaxSec=" + strconv.Itoa(int(updateLimit/time.Second)), program}, args...)...)
	if err != nil {
		err = fmt.Errorf("see journalctl -u %s: %w", updateUnit, err)
	}
	return out, err
}

// installRuns reports whether an install that runInstall started runs still:
// it outlives the homestead-fix that started it.
func (h Host) installRuns(ctx context.Context) (bool, error) {
	out, err := h.Run(ctx, "systemctl", "is-active", updateUnit+".service")
	switch state := strings.TrimSpace(string(out)); state {
	case "inactive", "failed":
		return false, nil
	case "active", "activating", "deactivating", "reloading":
		return true, nil
	default:
		return false, fmt.Errorf("service: systemctl is-active %s: %q, %w", updateUnit, state, err)
	}
}

// allowOtherFUSE adds the line user_allow_other to /etc/fuse.conf, unless
// one is there, not commented out; with no file, it makes one, 0644, of that
// line. Uninstall leaves it: another program may rely on it.
func allowOtherFUSE(h Host) error {
	path := h.path(fuseConfPath)
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("service: read %s: %w", fuseConfPath, err)
	}
	text := string(old)
	for line := range strings.Lines(text) {
		if strings.TrimSpace(line) == "user_allow_other" {
			return nil
		}
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return writeIfChanged(path, text+"user_allow_other\n", fileMode)
}

// awaitManager waits until the account's systemd user manager runs, which
// linger starts: the unit needs it. systemctl is-active answers "active" for
// a unit that runs, and fails with another word for one that does not, which
// is an answer here, not an error.
func awaitManager(ctx context.Context, h Host, uid int) error {
	unit := fmt.Sprintf("user@%d.service", uid)
	deadline := time.Now().Add(managerWait)
	for {
		out, err := h.Run(ctx, "systemctl", "is-active", unit)
		state := strings.TrimSpace(string(out))
		if state == "active" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("service: %s is not active after %v (systemctl says %q, %v): the account's systemd user manager did not start", unit, managerWait, state, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(managerPoll):
		}
	}
}

// uninstall stops the service, keeps systemd from starting it at boot,
// removes its unit, has systemd read its units again, takes the setuid bit
// off the fix helper, and says what it left, by the account's entry in
// /etc/passwd. With no entry, it still removes the service, and then says
// it can't tell where the data is.
func uninstall(ctx context.Context, h Host) error {
	switch _, err := os.Stat(h.path(unitPath)); {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("service: the service is not installed: %s does not exist", unitPath)
	case err != nil:
		return fmt.Errorf("service: check for an installed service: %w", err)
	}
	if err := h.run(ctx, "systemctl", "disable", "--now", unitName); err != nil {
		return err
	}
	if err := removeFile(h.path(unitPath)); err != nil {
		return err
	}
	if err := h.run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if err := h.clearHelper(); err != nil {
		return err
	}
	entry, found, err := h.lookup()
	if err != nil {
		return fmt.Errorf("service: stopped Homestead and removed its unit, but can't tell where its data is: %w", err)
	}
	if !found {
		return fmt.Errorf("service: stopped Homestead and removed its unit, but can't tell where its data is: %s is not in /etc/passwd", Account)
	}
	fmt.Fprintf(h.Out, "Stopped Homestead and removed its unit. It left the %s account and its data. To remove them:\n", Account)
	fmt.Fprintf(h.Out, "  sudo loginctl disable-linger %s\n  sudo userdel %s\n  %s\n", Account, Account, doctor.CommandLine([]string{"sudo", "rm", "-rf", "--one-file-system", entry.home}))
	fmt.Fprintf(h.Out, "Podman may also leave /dev/shm/libpod_rootless_lock_%d and /var/tmp/intermediate-mountpoint-%d.0.\n", entry.uid, entry.uid)
	return nil
}
