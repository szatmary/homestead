package podman

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/szatmary/homestead/internal/devices"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/rootfix"
)

const (
	// subIDCount is the number of sub-user IDs, and of sub-group IDs, that
	// the account needs for its containers' user namespaces: 64 of
	// containerIDs each.
	subIDCount = 4194304

	namespacesTimeout = 30 * time.Second
)

// rootPath is path under the engine's root.
func (e *engine) rootPath(path string) string { return filepath.Join(e.root, path) }

// accountCheck is the Doctor's check that this process runs as the homestead
// account, and that the account is set up: sub-IDs for its containers' user
// namespaces, and its home in the data directory. It reports the first thing
// wrong, with what sets it right: install gives the account neither sub-IDs
// nor another home (spec §7.2).
func (e *engine) accountCheck() doctor.Check {
	c := doctor.Check{Name: "Account"}
	if e.euid == 0 {
		c.Found, c.Fix = "runs as root", doctor.InstallCommand
		return c
	}
	least := uint64(subIDCount)
	for _, file := range []string{"/etc/subuid", "/etc/subgid"} {
		total, err := e.subIDs(file)
		if err != nil {
			c.Found, c.Fix = err.Error(), "correct "+file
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
		c.Fix = "add " + thousands(subIDCount) + " to /etc/subuid and /etc/subgid"
		return c
	}
	home, err := e.home()
	if err != nil {
		c.Found, c.Fix = err.Error(), "correct /etc/passwd"
		return c
	}
	if home != e.dataDir {
		c.Found = fmt.Sprintf("home is %s, not %s", home, e.dataDir)
		c.Fix = fmt.Sprintf("change the home from %s to %s", home, e.dataDir)
		return c
	}
	c.OK, c.Found = true, e.account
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
		// Another account's line is not this check's to judge, however it
		// is written.
		f := strings.Split(line, ":")
		if f[0] != e.account && f[0] != e.accountUID {
			continue
		}
		if len(f) != 3 {
			return 0, fmt.Errorf("%s line %d is not name:first:count", file, n)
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

// startsAtBootCheck is the Doctor's check that the account's containers start
// at boot and run with nobody logged in: systemd keeps the account's manager
// running (linger), which a file in /var/lib/systemd/linger says.
func (e *engine) startsAtBootCheck() doctor.Check {
	c := doctor.Check{Name: "Starts at boot", Fix: doctor.InstallCommand}
	_, err := os.Stat(e.rootPath("/var/lib/systemd/linger/" + e.account))
	switch {
	case err == nil:
		c.OK, c.Fix, c.Found = true, "", "yes"
	case errors.Is(err, fs.ErrNotExist):
		c.Found = "no"
	default:
		c.Found = err.Error()
	}
	return c
}

// userNamespacesCheck is the Doctor's check that Podman can make a user
// namespace for a container, by making one for a command that prints its
// group map. When it cannot, the fix is by the cause: no Podman and a process
// of root's are other checks' failures, and are named so. A command that
// outlives the check's limit, namespacesLimit, says so, with the limit. From the map it
// keeps h, the device group's ID in the account's namespace, and where the
// namespace maps the group, it has the placeholder hold it (ensureHold): one
// it can't have fails the check, which blocks the node, as any container
// started could be given the ID and refused.
func (e *engine) userNamespacesCheck(ctx context.Context) doctor.Check {
	c := doctor.Check{Name: "User namespaces"}
	ctx, cancel := withLimit(ctx, e.namespacesLimit)
	defer cancel()
	out, err := e.run(ctx, nil, e.podmanPath, "unshare", "cat", "/proc/self/gid_map")
	if err = endOf(ctx, err); err != nil {
		_, slow := errors.AsType[*limitError](err)
		switch {
		case errors.Is(err, exec.ErrNotFound):
			c.Found, c.Fix = "needs Podman", e.podmanCheck(ctx).Fix
		case slow:
			c.Found, c.Fix = err.Error(), e.namespacesFix()
		case e.euid == 0:
			c.Found, c.Fix = "runs as root", doctor.InstallCommand
		default:
			c.Found, c.Fix = lastLine(out, err), e.namespacesFix()
		}
		return c
	}
	h, err := e.deviceGroupID(out)
	if err != nil {
		c.Found, c.Fix = err.Error(), "correct /etc/group"
		return c
	}
	e.h.Store(h)
	if h != 0 {
		if err := endOf(ctx, e.ensureHold(ctx, h)); err != nil {
			c.Found, c.Fix = "can't keep "+devices.Hold+": "+err.Error(), "check the account's Podman"
			return c
		}
	}
	c.OK, c.Found = true, "allowed"
	return c
}

// deviceGroupID returns the device group's ID in the account's namespace,
// whose gid_map is gidMap: 0 when the host has no such group, or the map
// doesn't hold it.
func (e *engine) deviceGroupID(gidMap []byte) (uint32, error) {
	groups, err := fs.ReadFile(e.sys, "etc/group")
	if err != nil {
		return 0, fmt.Errorf("read /etc/group: %w", err)
	}
	gid, err := devices.GroupID(groups)
	if err != nil || gid == 0 {
		return 0, err
	}
	h, _ := devices.NamespaceID(gidMap, gid)
	return h, nil
}

// lastLine is the last line of out that is not empty, where Podman ends with
// its error after any warnings; with none, the error.
func lastLine(out []byte, err error) string {
	if last := finalLine(out); last != "" {
		return last
	}
	return err.Error()
}

// finalLine is the last line of out that is not empty, where Podman writes
// what it answers after any warnings; "" when there is none.
func finalLine(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// namespacesFix is the fix for a user namespace that Podman cannot make, by
// the cause: no newuidmap, no namespaces in the kernel, or a limit of 0; else
// Ubuntu's AppArmor, which refuses them to a program it has a profile for.
func (e *engine) namespacesFix() string {
	if _, err := e.lookPath("newuidmap"); err != nil {
		osRelease, err := os.ReadFile(e.rootPath("/etc/os-release"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "install newuidmap; the node's OS is unknown, as " + err.Error()
		}
		if _, ok := rootfix.InstallCommands(osRelease, rootfix.Uidmap); ok {
			return doctor.FixCommand
		}
		return "install newuidmap"
	}
	limit, err := os.ReadFile(e.rootPath("/proc/sys/user/max_user_namespaces"))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "kernel has no user namespaces"
	case err != nil:
		return "can't read max_user_namespaces: " + err.Error()
	case strings.TrimSpace(string(limit)) == "0":
		return "set user.max_user_namespaces above 0; every account gets them"
	}
	return "Ubuntu's AppArmor may block Podman: see its podman profile"
}
