// Package service makes `homestead daemon` this machine's system service
// (spec §5, `homestead install` and `homestead uninstall`): a systemd unit
// on Linux, and a launchd daemon on macOS. The service runs the daemon as the
// account that Install sets up, homestead on Linux and _homestead on macOS,
// from boot, once the network is up, and starts it again whenever it stops.
// Install also puts the fix helper, homestead-fix, in place, setuid root,
// for the daemon to run. Install and Uninstall run as root.
//
// The files split it by system: this one holds what both share, and the
// text of the files each system's service needs, which every system's tests
// check; service_linux.go and service_darwin.go hold where each system keeps
// them, and how each installs and uninstalls the service.
package service

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

// macAccount is the account, and the group, that run the daemon on macOS.
const macAccount = "_homestead"

// label is the launchd daemon's name.
const label = "org.homestead.daemon"

// stopLimit is how long systemd (systemdUnit's TimeoutStopSec) and launchd
// (launchdPlist's ExitTimeOut) give the daemon to stop before they kill it:
// above its own bound of 60 seconds, in which it finishes the file calls of
// its shares, and tells their nodes which ran (daemon's shareCallsLimit).
const stopLimit = 90 * time.Second

// fileMode is the mode of each file install writes, the service's unit and
// /etc/fuse.conf: root writes it, and every user may read it, as launchd
// requires of the unit, and FUSE of its configuration.
const fileMode = 0o644

// writtenBy heads each file Install writes, for whoever opens it.
const writtenBy = "Written by homestead install. homestead uninstall removes it."

// The fix helper, homestead-fix (cmd/homestead-fix), which does root's jobs
// for the daemon. Install copies it from the folder of the homestead binary
// to HelperPath, in a folder only root may change, owned by root, in the
// account's group, with helperMode: it runs as root, and only root and the
// account may start it.
const (
	helperName = "homestead-fix"
	helperMode = "4750"
)

// helperFolderMode is the mode of the fix helper's folder when Install
// makes it: root's, and every user may read it.
const helperFolderMode = 0o755

// clearedMode is the mode Uninstall leaves the fix helper with: a plain
// binary's, which runs as whoever starts it.
const clearedMode = 0o755

// logDir is the directory of the daemon's logs on macOS, which the
// _homestead account owns.
const logDir = "/Library/Logs/Homestead"

// logPath is the daemon's log on macOS, which the daemon writes, and
// rotates by size, itself (--log-file, package logfile): launchd opens a
// daemon's output once, as it starts it, so nothing outside the daemon
// could rotate it. On Linux, the journal keeps the daemon's output, and
// rotates it.
const logPath = logDir + "/homestead.log"

// crashLogPath is where launchd writes the macOS daemon's stderr: why the
// daemon stopped, if it stopped with an error; the Go runtime's own output
// as the daemon crashes, which no logger writes; and a rotation of the log
// that failed. Nothing rotates it: the daemon writes to it only as it
// stops, or once for each limit's worth of log (package logfile) while its
// rotation fails.
const crashLogPath = logDir + "/homestead.crash.log"

// Host is the machine Install and Uninstall change.
type Host struct {
	// Root is the prefix of every system path they read and write: "" on a
	// machine, a temporary directory in a test.
	Root string
	// Run runs the system's command name with args, and returns what it
	// printed, stdout and stderr, and its error.
	Run func(ctx context.Context, name string, args ...string) ([]byte, error)
	// Out is where they say what they did and what they left.
	Out io.Writer
	// Version is the release of the program that this is, and ProgramVersion
	// reads that of the program at a path: release.ProgramVersion, or a test's,
	// whose errors are as its.
	Version        string
	ProgramVersion func(path string) (string, error)
}

// Install sets up the account that runs the daemon, the daemon's data
// directory, the fix helper, and the service, which runs the daemon at
// binaryPath with the data directory dataDir, and restarts the service, so
// that a node takes a new binary by running Install again (see
// service_linux.go and service_darwin.go for each system). Both paths must
// be absolute, the binary one that group and others can neither change nor
// replace (checkBinary), with the helper beside it that they can't either
// (helperBeside), and the data directory one whose parents only root may
// add to (checkRootsOnly), as the fix helper's folder must be
// (prepareHelperFolder). The caller must be root.
//
// Installs may run at once, as one by hand and one by homestead-fix. The last
// programs put in place end up running, with their own helper and unit: each
// install writes the helper and the unit under the lock that PutPrograms holds,
// only if the programs there are its own release's still (ownPrograms), and
// then restarts the service. So the install that put the last programs writes
// last and, as any restart after that, starts them.
func Install(ctx context.Context, h Host, binaryPath, dataDir string) error {
	if err := checkPath("the homestead binary", binaryPath); err != nil {
		return err
	}
	if err := checkPath("the data directory", dataDir); err != nil {
		return err
	}
	if err := checkBinary("homestead", binaryPath); err != nil {
		return err
	}
	helper, err := helperBeside(binaryPath)
	if err != nil {
		return err
	}
	if err := h.checkRootsOnly("the data directory", dataDir, os.Geteuid()); err != nil {
		return err
	}
	if err := h.prepareHelperFolder(os.Geteuid()); err != nil {
		return err
	}
	return install(ctx, h, binaryPath, helper, dataDir)
}

// helperBeside returns the path of the fix helper in the folder of the
// homestead binary at binaryPath, symlinks resolved, once checkBinary
// passes it: Install makes a copy of it setuid root. One that is missing is
// an error that names its path.
func helperBeside(binaryPath string) (string, error) {
	path := filepath.Join(filepath.Dir(binaryPath), helperName)
	resolved, err := filepath.EvalSymlinks(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("service: %s is missing: install takes %s from the homestead binary's folder", path, helperName)
	case err != nil:
		return "", fmt.Errorf("service: find %s: %w", path, err)
	}
	if err := checkBinary(helperName, resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

// prepareHelperFolder makes the fix helper's folder, helperFolderMode, if
// it is missing, once checkRootsOnly passes it and every folder above it
// for euid, the user install runs as, root: another user who could change
// one could put their own program where the daemon runs the helper.
func (h Host) prepareHelperFolder(euid int) error {
	if err := h.checkRootsOnly("the fix helper", HelperPath, euid); err != nil {
		return err
	}
	dir := filepath.Dir(HelperPath)
	switch err := os.Mkdir(h.path(dir), helperFolderMode); {
	case errors.Is(err, fs.ErrExist):
		return nil
	case err != nil:
		return fmt.Errorf("service: make %s: %w", dir, err)
	}
	// The umask may have taken bits off the mode Mkdir gave it.
	if err := os.Chmod(h.path(dir), helperFolderMode); err != nil {
		return fmt.Errorf("service: set the mode of %s: %w", dir, err)
	}
	return nil
}

// installHelper writes a fresh copy of the fix helper at source, which
// helperBeside checked, to HelperPath, owned by root, in group, with
// helperMode, on every install: install(1) writes it beside HelperPath,
// and a rename puts it there, in place of whatever was there, which it
// never follows. So there is a setuid helper at every moment. The helper it
// replaced then loses its setuid bit, through the file that is still open: a
// hard link to it, which on a Mac any user may make to a file they don't own,
// keeps no setuid copy of an old helper. A link at HelperPath has nothing to
// clear: the rename replaces the link itself. Nothing is left beside
// HelperPath, not even what an install that was killed left. The source stays
// as it is, a plain binary.
func (h Host) installHelper(ctx context.Context, group, source string) (err error) {
	next := filepath.Join(filepath.Dir(HelperPath), "."+helperName+".new")
	if err := removeIfThere(h.path(next)); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, removeIfThere(h.path(next))) }()
	if err := h.run(ctx, "install", "-o", "root", "-g", group, "-m", helperMode, source, next); err != nil {
		return err
	}
	old, err := h.openHelper()
	if err != nil && !errors.Is(err, errHelperLink) {
		return err
	}
	if old != nil {
		defer func() { err = errors.Join(err, old.Close()) }()
	}
	if err := replaceFile(h.path(next), h.path(HelperPath)); err != nil {
		return fmt.Errorf("service: put %s in place: %w", HelperPath, err)
	}
	if old != nil {
		return clearSetuid(old)
	}
	return nil
}

// removeIfThere removes the file at path, if there is one.
func removeIfThere(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("service: %w", err)
	}
	return nil
}

// replaceFile renames the file at from to the path to, in place of what is
// there, so that a power cut leaves the one or the other whole: what from
// holds is on the disk before, and the rename is once it returns.
func replaceFile(from, to string) (err error) {
	// Open before the rename, so that it is not made if it can't be.
	folder, err := os.Open(filepath.Dir(to))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, folder.Close()) }()
	if err := syncPath(from); err != nil {
		return err
	}
	if err := os.Rename(from, to); err != nil {
		return err
	}
	return folder.Sync()
}

// syncPath has the file at path written to the disk.
func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// Uninstall stops the service, and removes its unit. It leaves the account,
// its home, the data directory, and everything in it, and says how to remove
// them; and the fix helper, which it no longer lets run as root
// (clearHelper). The caller must be root.
func Uninstall(ctx context.Context, h Host) error { return uninstall(ctx, h) }

// clearHelper takes the setuid bit off the fix helper at HelperPath, which
// Uninstall leaves, as it leaves the binaries (clearSetuid). A link there
// is an error, and is left as it is; no helper is nothing to clear.
func (h Host) clearHelper() error {
	f, err := h.openHelper()
	switch {
	case errors.Is(err, errHelperLink):
		return fmt.Errorf("service: %s is a symbolic link, which uninstall doesn't follow: remove it", HelperPath)
	case f == nil || err != nil:
		return err
	}
	return errors.Join(clearSetuid(f), f.Close())
}

// errHelperLink is openHelper's error for a symbolic link at HelperPath.
var errHelperLink = errors.New("a symbolic link")

// openHelper opens the fix helper at HelperPath, without following a symbolic
// link: nil if there is none. A link there is errHelperLink, and what is not a
// file another error.
func (h Host) openHelper() (*os.File, error) {
	f, err := os.OpenFile(h.path(HelperPath), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case errors.Is(err, syscall.ELOOP):
		return nil, errHelperLink
	case err != nil:
		return nil, fmt.Errorf("service: open %s: %w", HelperPath, err)
	}
	info, err := f.Stat()
	switch {
	case err != nil:
		err = fmt.Errorf("service: check %s: %w", HelperPath, err)
	case !info.Mode().IsRegular():
		err = fmt.Errorf("service: %s is not a file: remove it", HelperPath)
	default:
		return f, nil
	}
	return nil, errors.Join(err, f.Close())
}

// clearSetuid gives the fix helper open as f clearedMode, no setuid bit.
func clearSetuid(f *os.File) error {
	if err := f.Chmod(clearedMode); err != nil {
		return fmt.Errorf("service: take the setuid bit off %s: %w", HelperPath, err)
	}
	return nil
}

// checkHome refuses an existing account whose home is not dataDir: Install
// made it for another data directory (spec §7.2).
func checkHome(account, home, dataDir string) error {
	if home != dataDir {
		return fmt.Errorf("service: the %s account's home is %s, not the data directory %s", account, home, dataDir)
	}
	return nil
}

// path is the system path p under the host's root.
func (h Host) path(p string) string { return filepath.Join(h.Root, p) }

// run runs the system's command name with args, and returns an error that
// names it, with what it printed, if it fails.
func (h Host) run(ctx context.Context, name string, args ...string) error {
	out, err := h.Run(ctx, name, args...)
	if err != nil {
		return fmt.Errorf("service: %s: %w: %s", strings.Join(append([]string{name}, args...), " "), err, bytes.TrimSpace(out))
	}
	return nil
}

// makeDirs makes each of dirs that is missing, mode 0700, owned by account
// and its group, with one install command. One that exists, and everything in
// it, is left as it is: the account owns it, so root acts on no path in it.
// The caller must pass dirs whose parents are root's, so that no one else can
// put anything at a path between the check and the command: Install checks
// the data directory's (checkRootsOnly), and every other dir is a fixed
// system path.
func (h Host) makeDirs(ctx context.Context, account string, dirs ...string) error {
	var missing []string
	for _, dir := range dirs {
		switch _, err := os.Stat(h.path(dir)); {
		case errors.Is(err, fs.ErrNotExist):
			missing = append(missing, dir)
		case err != nil:
			return fmt.Errorf("service: check %s: %w", dir, err)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return h.run(ctx, "install", append([]string{"-d", "-m", "0700", "-o", account, "-g", account}, missing...)...)
}

// writeIfChanged writes text to the file path, with mode, unless the file
// holds text already.
func writeIfChanged(path, text string, mode os.FileMode) error {
	switch old, err := os.ReadFile(path); {
	case err == nil && string(old) == text:
		return nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("service: read %s: %w", path, err)
	}
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		return fmt.Errorf("service: write %s: %w", path, err)
	}
	return nil
}

// removeFile removes the service's file at path.
func removeFile(path string) error {
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("service: remove %s: %w", path, err)
	}
	return nil
}

// checkPath refuses a path, of what, that is not absolute, or that holds a
// control character, which no unit can hold.
func checkPath(what, path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("service: the path of %s, %q, is not absolute", what, path)
	}
	if strings.ContainsFunc(path, unicode.IsControl) {
		return fmt.Errorf("service: the path of %s, %q, holds a control character", what, path)
	}
	return nil
}

// groupOrOtherWrite are the mode bits that let group or others write a file,
// or add, rename and remove a directory's entries.
const groupOrOtherWrite = 0o022

// checkBinary refuses the binary name at path, homestead or homestead-fix,
// both of which run as root, unless it is a file that only its owner may
// write, and no directory on its path lets group or others put another file
// in its place (writable by them, and not sticky: in a sticky directory, as
// /tmp, they cannot rename or remove what they do not own). Each refusal
// names the path, as key files others may read are refused.
func checkBinary(name, path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("service: the %s binary: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("service: the %s binary, %s, is not a file", name, path)
	}
	if mode := info.Mode(); mode.Perm()&groupOrOtherWrite != 0 {
		return fmt.Errorf("service: the %s binary %s, which runs as root, may be written by group or others (mode %04o): run chmod go-w on it", name, path, mode.Perm())
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err != nil {
			return fmt.Errorf("service: a directory on the %s binary's path: %w", name, err)
		}
		if mode := info.Mode(); mode.Perm()&groupOrOtherWrite != 0 && mode&fs.ModeSticky == 0 {
			return fmt.Errorf("service: the directory %s (mode %04o), on the path of the %s binary, which runs as root, lets group or others put another binary in its place: run chmod go-w on it, or install a binary kept elsewhere", dir, mode.Perm(), name)
		}
		if dir == filepath.Dir(dir) {
			return nil
		}
	}
}

// checkRootsOnly refuses path, of what, unless each of its parents that
// exists is a directory that only euid, the user install runs as, root, may
// add to: owned by it, and writable by neither group nor others, sticky or
// not. Root makes what is at path, and acts on it by name, so no one else
// may put anything there between the check and the command (makeDirs,
// installHelper). A missing parent is no risk: install makes it, root's.
func (h Host) checkRootsOnly(what, path string, euid int) error {
	dir, err := h.othersFolder(what, path, euid)
	switch {
	case dir == nil || err != nil:
		return err
	case dir.mode&groupOrOtherWrite != 0:
		return fmt.Errorf("service: the directory %s (mode %04o), on the path of %s, which homestead install writes as root, lets group or others add to it: run chmod go-w on it", dir.path, dir.mode, what)
	}
	return fmt.Errorf("service: the directory %s (owner %d), on the path of %s, which homestead install writes as root, isn't root's, and its owner may add to it: make root its owner", dir.path, dir.owner, what)
}

// folder is a folder, and who may change it.
type folder struct {
	path  string
	mode  fs.FileMode // its permissions alone
	owner int
}

// othersFolder returns the nearest of the parents of path, of what, that a user
// other than root, a user ID, may add to; nil if there is none. One that is
// missing is passed over, and one that is no directory is an error.
func (h Host) othersFolder(what, path string, root int) (*folder, error) {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Stat(h.path(dir))
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return nil, fmt.Errorf("service: a directory on the path of %s: %w", what, err)
		case !info.IsDir():
			return nil, fmt.Errorf("service: %s, on the path of %s, is not a directory", dir, what)
		default:
			f := folder{path: dir, mode: info.Mode().Perm(), owner: int(info.Sys().(*syscall.Stat_t).Uid)}
			if f.mode&groupOrOtherWrite != 0 || f.owner != root {
				return &f, nil
			}
		}
		if dir == filepath.Dir(dir) {
			return nil, nil
		}
	}
}

// systemdUnit is the systemd unit that runs `homestead daemon --data-dir
// dataDir`, with the binary at binaryPath, as the homestead account, whose
// user ID is uid, from boot, after the network is up, and again five seconds
// after it stops, however it stopped. A stop gets stopLimit: systemd's own
// is shorter on some systems. The pause keeps a daemon that fails as
// it starts from reaching systemd's start limit, after which systemd would
// stop restarting it. The daemon talks to the account's systemd user manager,
// which its containers run in, so the unit names that manager's runtime
// directory and bus, and waits for it.
func systemdUnit(binaryPath, dataDir string, uid int) string {
	user := strconv.Itoa(uid)
	return "# " + writtenBy + `
[Unit]
Description=Homestead cluster node
Wants=network-online.target
After=network-online.target user@` + user + `.service
Requires=user@` + user + `.service

[Service]
User=homestead
Group=homestead
Environment=XDG_RUNTIME_DIR=/run/user/` + user + `
Environment=DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/` + user + `/bus
UMask=0077
ExecStart=` + systemdWord(binaryPath) + " daemon --data-dir " + systemdWord(dataDir) + `
Restart=always
RestartSec=5s
TimeoutStopSec=` + strconv.Itoa(int(stopLimit/time.Second)) + `s

[Install]
WantedBy=multi-user.target
`
}

// systemdWord returns s as one word of a systemd command line, which systemd
// reads back as s: its specifiers (%) and variables ($) escaped, and quoted,
// if it holds a space, a quote, a backslash or a semicolon.
func systemdWord(s string) string {
	s = strings.NewReplacer("%", "%%", "$", "$$").Replace(s)
	if !strings.ContainsAny(s, " \t\"'\\;") {
		return s
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// launchdPlist is the launchd daemon that runs `homestead daemon --data-dir
// dataDir --log-file logPath`, with the binary at binaryPath, as the
// _homestead account, with the umask 63 (077, as the Linux unit's), from
// boot, and again whenever it stops. Its stderr goes to crashLogPath: launchd
// discards a daemon's output unless it is told where to write it. The daemon
// writes nothing to stdout, so launchd is given no file for it. A stop gets
// stopLimit: launchd's own may be shorter.
func launchdPlist(binaryPath, dataDir string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- ` + writtenBy + ` -->
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + label + `</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + xmlText(binaryPath) + `</string>
		<string>daemon</string>
		<string>--data-dir</string>
		<string>` + xmlText(dataDir) + `</string>
		<string>--log-file</string>
		<string>` + logPath + `</string>
	</array>
	<key>UserName</key>
	<string>` + macAccount + `</string>
	<key>GroupName</key>
	<string>` + macAccount + `</string>
	<key>Umask</key>
	<integer>63</integer>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ExitTimeOut</key>
	<integer>` + strconv.Itoa(int(stopLimit/time.Second)) + `</integer>
	<key>StandardErrorPath</key>
	<string>` + crashLogPath + `</string>
</dict>
</plist>
`
}

// xmlText returns s escaped as XML character data.
func xmlText(s string) string {
	var b strings.Builder
	// xml.EscapeText fails only if its writer does; a strings.Builder never
	// does.
	if err := xml.EscapeText(&b, []byte(s)); err != nil {
		panic(err)
	}
	return b.String()
}
