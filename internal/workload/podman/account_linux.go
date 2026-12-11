package podman

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/szatmary/homestead/internal/doctor"
)

const (
	// subIDCount is the number of sub-user IDs, and of sub-group IDs, that
	// the account needs for its containers' user namespaces.
	subIDCount = 4194304

	installFix = "sudo homestead install"
	fixFix     = "sudo homestead fix"

	namespacesTimeout = 30 * time.Second
)

// rootPath is path under the engine's root.
func (e *engine) rootPath(path string) string { return filepath.Join(e.root, path) }

// accountCheck is the Doctor's check that this process runs as the homestead
// account, and that the account is set up: sub-IDs for its containers' user
// namespaces, and its home in the data directory. It reports the first thing
// wrong.
func (e *engine) accountCheck() doctor.Check {
	c := doctor.Check{Name: "Account", Fix: installFix}
	if e.euid == 0 {
		c.Found = "runs as root"
		return c
	}
	least := uint64(subIDCount)
	for _, file := range []string{"/etc/subuid", "/etc/subgid"} {
		total, err := e.subIDs(file)
		if err != nil {
			c.Found = err.Error()
			return c
		}
		least = min(least, total)
	}
	if least < subIDCount {
		if least == 0 {
			c.Found = "no sub-IDs"
		} else {
			c.Found = thousands(least) + " sub-IDs, needs " + thousands(subIDCount)
		}
		return c
	}
	home, err := e.home()
	if err != nil {
		c.Found = err.Error()
		return c
	}
	if home != e.dataDir {
		c.Found = fmt.Sprintf("home is %s, not %s", home, e.dataDir)
		return c
	}
	c.OK, c.Fix, c.Found = true, "", e.account
	return c
}

// subIDs adds up the ranges of the account in file (/etc/subuid or
// /etc/subgid), whose lines are name:first:count, the name being the
// account's name or its numeric user ID. A file that does not exist has none.
func (e *engine) subIDs(file string) (uint64, error) {
	text, err := os.ReadFile(e.rootPath(file))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", file, err)
	}
	var total uint64
	sc := bufio.NewScanner(bytes.NewReader(text))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, ":")
		if len(f) != 3 {
			return 0, fmt.Errorf("%s line %d is not name:first:count", file, n)
		}
		if f[0] != e.account && f[0] != e.accountUID {
			continue
		}
		count, err := strconv.ParseUint(f[2], 10, 32)
		if err != nil {
			return 0, fmt.Errorf("%s line %d has the count %q, not a number", file, n, f[2])
		}
		total += count
	}
	return total, sc.Err()
}

// home reads the account's home directory from /etc/passwd.
func (e *engine) home() (string, error) {
	text, err := os.ReadFile(e.rootPath("/etc/passwd"))
	if err != nil {
		return "", fmt.Errorf("read /etc/passwd: %w", err)
	}
	for _, line := range strings.Split(string(text), "\n") {
		f := strings.Split(line, ":")
		if len(f) == 7 && f[0] == e.account {
			return f[5], nil
		}
	}
	return "", fmt.Errorf("%s is not in /etc/passwd", e.account)
}

// thousands writes n with a comma between each three digits.
func thousands(n uint64) string {
	s := strconv.FormatUint(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// lingerCheck is the Doctor's check that systemd keeps the account's manager
// running without a login: it has a file in /var/lib/systemd/linger.
func (e *engine) lingerCheck() doctor.Check {
	c := doctor.Check{Name: "Linger", Fix: installFix}
	_, err := os.Stat(e.rootPath("/var/lib/systemd/linger/" + e.account))
	switch {
	case err == nil:
		c.OK, c.Fix, c.Found = true, "", "on"
	case errors.Is(err, fs.ErrNotExist):
		c.Found = "off"
	default:
		c.Found = err.Error()
	}
	return c
}

// userNamespacesCheck is the Doctor's check that Podman can make a user
// namespace for a container, by making one for a command that does nothing.
// When it cannot, the fix is by the cause.
func (e *engine) userNamespacesCheck(ctx context.Context) doctor.Check {
	c := doctor.Check{Name: "User namespaces"}
	ctx, cancel := context.WithTimeout(ctx, namespacesTimeout)
	defer cancel()
	out, err := e.run(ctx, e.podmanPath, "unshare", "true")
	if err == nil {
		c.OK, c.Found = true, "allowed"
		return c
	}
	c.Found, _, _ = strings.Cut(strings.TrimSpace(string(out)), "\n")
	if c.Found == "" {
		c.Found = err.Error()
	}
	switch {
	case e.lookPathMissing("newuidmap"):
		c.Fix = fixFix
	case e.maxUserNamespaces() == "0":
		c.Fix = "set user.max_user_namespaces above 0; every account gets them"
	default:
		c.Fix = "Ubuntu's AppArmor may block Podman: see its podman profile"
	}
	return c
}

// lookPathMissing says whether the command is not on the path.
func (e *engine) lookPathMissing(command string) bool {
	_, err := e.lookPath(command)
	return err != nil
}

// maxUserNamespaces reads the limit on user namespaces, "" if it is not there.
func (e *engine) maxUserNamespaces() string {
	text, err := os.ReadFile(e.rootPath("/proc/sys/user/max_user_namespaces"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(text))
}
