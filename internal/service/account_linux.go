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
)

const (
	// accountName is the account that runs the daemon and its containers.
	accountName = "homestead"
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

// lookup reads the account named accountName from /etc/passwd under the
// host's root: false if there is none.
func (h Host) lookup() (passwdEntry, bool, error) {
	text, err := os.ReadFile(h.path("/etc/passwd"))
	if err != nil {
		return passwdEntry{}, false, fmt.Errorf("service: read /etc/passwd: %w", err)
	}
	for line := range strings.SplitSeq(string(text), "\n") {
		f := strings.Split(line, ":")
		if len(f) != 7 || f[0] != accountName {
			continue
		}
		uid, err := strconv.Atoi(f[2])
		if err != nil {
			return passwdEntry{}, false, fmt.Errorf("service: the user ID of %s in /etc/passwd is %q, not a number", accountName, f[2])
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
			return 0, fmt.Errorf("service: an account named %s exists that homestead install didn't make (UID %d, shell %s): remove or rename it", accountName, entry.uid, entry.shell)
		}
		return entry.uid, checkHome(accountName, entry.home, dataDir)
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
		"--user-group", "--no-create-home", "--home-dir", dataDir, "--shell", nologin, accountName); err != nil {
		return 0, err
	}
	if entry, found, err = h.lookup(); err != nil || !found {
		return 0, errors.Join(fmt.Errorf("service: useradd made no account named %s", accountName), err)
	}
	return entry.uid, nil
}
