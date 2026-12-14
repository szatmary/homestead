package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/szatmary/homestead/internal/devices"
)

const (
	// Account is the account that runs the daemon and its containers: with
	// root, the one account that may run homestead-fix.
	Account = "homestead"
	// subIDCount is the number of sub-user IDs, and of sub-group IDs, that
	// its containers' user namespaces need.
	subIDCount = 4194304
	// systemUIDLimit is the first user ID of an ordinary user: the account
	// Homestead makes is a system account, below it.
	systemUIDLimit = 1000
)

// nologins are the programs useradd may give an account as its shell, in the
// order it tries them.
var nologins = []string{"/usr/sbin/nologin", "/sbin/nologin"}

// passwdEntry is a line of /etc/passwd.
type passwdEntry struct {
	uid         int
	home, shell string
}

// lookup reads the account named Account from /etc/passwd under the
// host's root: false if there is none.
func (h Host) lookup() (passwdEntry, bool, error) {
	text, err := os.ReadFile(h.path("/etc/passwd"))
	if err != nil {
		return passwdEntry{}, false, fmt.Errorf("service: read /etc/passwd: %w", err)
	}
	for line := range strings.SplitSeq(string(text), "\n") {
		f := strings.Split(line, ":")
		if len(f) != 7 || f[0] != Account {
			continue
		}
		uid, err := strconv.Atoi(f[2])
		if err != nil {
			return passwdEntry{}, false, fmt.Errorf("service: the user ID of %s in /etc/passwd is %q, not a number", Account, f[2])
		}
		return passwdEntry{uid: uid, home: f[5], shell: f[6]}, true, nil
	}
	return passwdEntry{}, false, nil
}

// ensureAccount makes the homestead account, with its home in dataDir, unless
// it exists, and returns its user ID. An account of that name that Install
// did not make, which has an ordinary user ID or a login shell, is refused,
// and so is one with another home. Install does not check the account's
// sub-IDs: the Doctor's Account check reports a short range.
func ensureAccount(ctx context.Context, h Host, dataDir string) (int, error) {
	entry, found, err := h.lookup()
	if err != nil {
		return 0, err
	}
	if found {
		if base := path.Base(entry.shell); entry.uid >= systemUIDLimit || (base != "nologin" && base != "false") {
			return 0, fmt.Errorf("service: an account named %s exists that homestead install didn't make (UID %d, shell %s): remove or rename it", Account, entry.uid, entry.shell)
		}
		return entry.uid, checkHome(Account, entry.home, dataDir)
	}
	nologin := ""
	for _, p := range nologins {
		if _, err := os.Stat(h.path(p)); err == nil {
			nologin = p
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return 0, fmt.Errorf("service: look for %s: %w", p, err)
		}
	}
	if nologin == "" {
		return 0, fmt.Errorf("service: neither %s exists to be the account's shell", strings.Join(nologins, " nor "))
	}
	if err := h.run(ctx, "useradd", "--system", "--add-subids-for-system",
		"-K", "SUB_UID_COUNT="+strconv.Itoa(subIDCount), "-K", "SUB_GID_COUNT="+strconv.Itoa(subIDCount),
		"--user-group", "--no-create-home", "--home-dir", dataDir, "--shell", nologin, Account); err != nil {
		return 0, err
	}
	if entry, found, err = h.lookup(); err != nil || !found {
		return 0, errors.Join(fmt.Errorf("service: useradd made no account named %s", Account), err)
	}
	return entry.uid, nil
}

// ensureDeviceGroup makes the group that shared devices give access to,
// devices.Group, unless it exists, and gives the account, whose user ID is
// uid, the group's one ID in /etc/subgid, unless a line there does, by the
// account's name or its UID: a container's namespace can then map the group.
// The account joins no group, so the daemon itself can open no device.
func ensureDeviceGroup(ctx context.Context, h Host, uid int) error {
	gid, err := h.deviceGroup()
	if err != nil {
		return err
	}
	if gid == 0 {
		if err := h.run(ctx, "groupadd", "--system", devices.Group); err != nil {
			return err
		}
		if gid, err = h.deviceGroup(); err != nil || gid == 0 {
			return errors.Join(fmt.Errorf("service: groupadd made no group named %s", devices.Group), err)
		}
	}
	subgid, err := os.ReadFile(h.path("/etc/subgid"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("service: read /etc/subgid: %w", err)
	}
	id := strconv.FormatUint(uint64(gid), 10)
	for line := range strings.Lines(string(subgid)) {
		if l := strings.TrimSpace(line); l == Account+":"+id+":1" || l == strconv.Itoa(uid)+":"+id+":1" {
			return nil
		}
	}
	return h.run(ctx, "usermod", "--add-subgids", id+"-"+id, Account)
}

// deviceGroup reads devices.Group's ID from /etc/group under the host's
// root: 0 if there is none.
func (h Host) deviceGroup() (uint32, error) {
	groups, err := os.ReadFile(h.path("/etc/group"))
	if err != nil {
		return 0, fmt.Errorf("service: read /etc/group: %w", err)
	}
	return devices.GroupID(groups)
}
