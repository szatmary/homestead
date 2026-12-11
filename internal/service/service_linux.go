package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// unitName is the systemd unit's name, and unitPath where systemd reads it.
const (
	unitName = "homestead.service"
	unitPath = "/etc/systemd/system/" + unitName
)

// containersConf is what the account's Podman reads: its container logs go
// to files, which the daemon reads back for a failed container (spec §5.11),
// at most a mebibyte each.
const containersConf = `# Written by homestead install.
[containers]
log_driver = "k8s-file"
log_size_max = 1048576
`

const (
	// managerPoll and managerWait are how often, and for how long, install
	// asks whether the account's systemd user manager runs.
	managerPoll = 500 * time.Millisecond
	managerWait = 30 * time.Second
)

// install sets up the homestead account, its data directory and its linger,
// writes the unit, and restarts the service, as the steps of Install on Linux.
func install(ctx context.Context, h Host, binaryPath, dataDir string) error {
	uid, err := ensureAccount(ctx, h, dataDir)
	if err != nil {
		return err
	}
	if err := prepareDataDir(ctx, h, dataDir); err != nil {
		return err
	}
	if err := h.run(ctx, "loginctl", "enable-linger", accountName); err != nil {
		return err
	}
	if err := awaitManager(ctx, h, uid); err != nil {
		return err
	}
	changed, err := writeIfChanged(h.path(unitPath), systemdUnit(binaryPath, dataDir, uid), fileMode)
	if err != nil {
		return err
	}
	if changed {
		if err := h.run(ctx, "systemctl", "daemon-reload"); err != nil {
			return err
		}
	}
	if err := h.run(ctx, "systemctl", "enable", unitName); err != nil {
		return err
	}
	return h.run(ctx, "systemctl", "restart", unitName)
}

// prepareDataDir makes the account's home, the data directory, and the
// directories and the file of its Podman configuration, which are the
// account's alone: mode 0700 and 0600.
func prepareDataDir(ctx context.Context, h Host, dataDir string) error {
	config := filepath.Join(dataDir, ".config")
	containers := filepath.Join(config, "containers")
	var missing []string
	for _, dir := range []string{dataDir, config, containers} {
		switch _, err := os.Stat(h.path(dir)); {
		case errors.Is(err, fs.ErrNotExist):
			missing = append(missing, dir)
		case err != nil:
			return fmt.Errorf("service: check %s: %w", dir, err)
		}
	}
	if len(missing) > 0 {
		args := append([]string{"-d", "-m", "0700", "-o", accountName, "-g", accountName}, missing...)
		if err := h.run(ctx, "install", args...); err != nil {
			return err
		}
	}
	conf := filepath.Join(containers, "containers.conf")
	changed, err := writeIfChanged(h.path(conf), containersConf, 0o600)
	if err != nil || !changed {
		return err
	}
	return h.run(ctx, "chown", accountName+":"+accountName, conf)
}

// awaitManager waits until the account's systemd user manager runs, which
// linger starts: the unit needs it. systemctl is-active answers "active" for a unit that runs,
// and fails with another word for one that does not, which is an answer here,
// not an error.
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
// removes its unit, has systemd read its units again, and says what it left.
func uninstall(ctx context.Context, h Host, dataDir string) error {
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
	fmt.Fprintf(h.Out, "Stopped Homestead and removed its unit. It left the %s account and its data. To remove them:\n", accountName)
	fmt.Fprintf(h.Out, "  sudo loginctl disable-linger %s\n  sudo userdel %s\n  sudo rm -rf %s\n", accountName, accountName, dataDir)
	if entry, found, err := h.lookup(); err != nil {
		return err
	} else if found {
		fmt.Fprintf(h.Out, "Podman may also leave /dev/shm/libpod_rootless_lock_%d and /var/tmp/intermediate-mountpoint-%d.0.\n", entry.uid, entry.uid)
	}
	return nil
}
