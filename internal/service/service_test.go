package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/szatmary/homestead/internal/release"
)

// These tests read the units' text, and check the binary Install refuses
// (checkBinary). install_linux_test.go and install_darwin_test.go run Install
// and Uninstall on a temporary root, with a fake Run.

// unitTexts are the two units, each with its golden file and the data
// directory it is checked with: the default of its system
// (nodefiles.DefaultDir).
var unitTexts = []struct {
	goos    string
	text    func(binaryPath, dataDir string) string
	golden  string
	dataDir string
}{
	{"linux", func(binaryPath, dataDir string) string { return systemdUnit(binaryPath, dataDir, 999) }, "testdata/homestead.service", "/var/lib/homestead"},
	{"darwin", launchdPlist, "testdata/org.homestead.daemon.plist", "/Library/Application Support/Homestead"},
}

// Each system's unit runs `homestead daemon --data-dir <dir>` as the
// homestead account, at boot, after the network is up, and again whenever it
// stops: on macOS with --log-file, and its stderr in a crash log of its own.
// The Linux golden file is the unit for the user ID 999.
func TestUnitFileContents(t *testing.T) {
	for _, c := range unitTexts {
		t.Run(c.goos, func(t *testing.T) {
			want, err := os.ReadFile(c.golden)
			if err != nil {
				t.Fatal(err)
			}
			if got := c.text("/usr/local/bin/homestead", c.dataDir); got != string(want) {
				t.Errorf("the %s unit is\n%s\nwant %s:\n%s", c.goos, got, c.golden, want)
			}
		})
	}
}

// The unit takes none of the hardening that the daemon's containers cannot
// live under (spec §7.1): their rootless Podman needs the account's own
// namespaces, mounts and temporary files.
func TestUnitHasNoHardening(t *testing.T) {
	unit := systemdUnit("/usr/local/bin/homestead", "/var/lib/homestead", 999)
	for _, key := range []string{"NoNewPrivileges", "ProtectSystem", "ReadWritePaths", "PrivateTmp"} {
		if strings.Contains(unit, key) {
			t.Errorf("the unit holds %s:\n%s", key, unit)
		}
	}
}

// A path that systemd or a plist would read otherwise is written so that
// each reads it as it is: systemd's specifiers and variables escaped, and a
// path with a space quoted; a plist's XML escaped.
func TestUnitFileQuotesPaths(t *testing.T) {
	binary, dataDir := `/opt/my "tools"/homestead`, `/srv/100%/$HOME&<data>\`
	for _, c := range []struct {
		goos string
		text func(binaryPath, dataDir string) string
		want string
	}{
		{"linux", func(binaryPath, dataDir string) string { return systemdUnit(binaryPath, dataDir, 999) }, `ExecStart="/opt/my \"tools\"/homestead" daemon --data-dir "/srv/100%%/$$HOME&<data>\\"` + "\n"},
		{"darwin", launchdPlist, "\t\t<string>/opt/my &#34;tools&#34;/homestead</string>\n\t\t<string>daemon</string>\n\t\t<string>--data-dir</string>\n\t\t<string>/srv/100%/$HOME&amp;&lt;data&gt;\\</string>\n"},
	} {
		if got := c.text(binary, dataDir); !strings.Contains(got, c.want) {
			t.Errorf("the %s unit for %q and %q is\n%s\nwant it to hold\n%s", c.goos, binary, dataDir, got, c.want)
		}
	}
}

// symlinkTrap is what a daemon that was taken over could leave in its data
// directory, which its account owns, for root to follow:
// .config/containers/containers.conf, a symlink to a file of root's outside
// the directory.
type symlinkTrap struct {
	dataDir string            // the data directory, under the host's root
	target  string            // the file the symlink points to
	before  map[string]string // what the data directory held, as tree reads it
}

const targetText = "root's file\n"

func setSymlinkTrap(t *testing.T, h Host, dataDir string) symlinkTrap {
	t.Helper()
	dir := filepath.Join(h.path(dataDir), ".config", "containers")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := h.path("/target")
	if err := os.WriteFile(target, []byte(targetText), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "containers.conf")); err != nil {
		t.Fatal(err)
	}
	return symlinkTrap{dataDir: dataDir, target: target, before: tree(t, h.path(dataDir))}
}

// check fails t if install changed anything in the data directory, or the
// file the symlink points to, or ran a command that names a path in the
// directory.
func (s symlinkTrap) check(t *testing.T, h Host, commands []string) {
	t.Helper()
	if after := tree(t, h.path(s.dataDir)); !maps.Equal(after, s.before) {
		t.Errorf("the data directory held\n%v\nbefore install, and\n%v\nafter", s.before, after)
	}
	if text, err := os.ReadFile(s.target); err != nil || string(text) != targetText {
		t.Errorf("the symlink's target holds %q (%v), want %q", text, err, targetText)
	}
	for _, c := range commands {
		if strings.Contains(c, s.dataDir+"/") {
			t.Errorf("ran %q, which names a path in the data directory", c)
		}
	}
}

// tree describes each entry in dir, symlinks unfollowed, by its path: its
// mode, and a symlink's target or a file's content.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		var what []byte
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			what = []byte(target)
		case info.Mode().IsRegular():
			if what, err = os.ReadFile(path); err != nil {
				return err
			}
		}
		entries[path] = fmt.Sprintf("%v %q", info.Mode(), what)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// helperText is what the fix helper beside the binary that binaryIn makes
// holds.
const helperText = "#!/bin/sh\n# homestead-fix\n"

// binaryIn makes a homestead binary, and the fix helper beside it, in a
// directory of its own inside a fresh temporary directory, and returns the
// binary's path, its symbolic links resolved, as install is given it.
func binaryIn(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "bin")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path, helper := filepath.Join(dir, "homestead"), filepath.Join(dir, helperName)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(helper, []byte(helperText), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, helper} {
		if err := os.Chmod(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	closeToOthers(t, dir)
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// closeToOthers sets the mode of dir, and of the directories above it up to
// os.TempDir(), all of which the test or the testing package made, 0755,
// whatever the umask made it (0775 under the umask 002 of the Pi's user).
// os.TempDir() and the directories above it, which the test does not own, are
// left as they are: on Linux, /tmp, which is sticky, and on macOS, $TMPDIR,
// which only its user may write, under directories that only root may.
func closeToOthers(t *testing.T, dir string) {
	t.Helper()
	for d := dir; d != filepath.Clean(os.TempDir()); d = filepath.Dir(d) {
		if d == filepath.Dir(d) {
			t.Fatalf("%s is not inside os.TempDir(), %s", dir, os.TempDir())
		}
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// testVersion is the release of the programs of a test that has only one, and
// fileVersion the ProgramVersion of every test: a file that holds "NAME
// VERSION" is of that release, "damaged" can't be read, and any other file is
// of testVersion.
const testVersion = "v0.1.0"

func fileVersion(path string) (string, error) {
	text, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if string(text) == "damaged" {
		return "", release.ErrDamaged
	}
	if _, version, ok := strings.Cut(string(text), " v"); ok {
		return "v" + version, nil
	}
	return testVersion, nil
}

// helperOf is the path of the fix helper that binaryIn made beside binary.
func helperOf(binary string) string {
	return filepath.Join(filepath.Dir(binary), helperName)
}

// runHelperCommand is what a fake host's Run does for install -o root -g
// GROUP -m MODE SOURCE PATH, which writes the fix helper, 4750, or a program,
// 0755: it copies the file, under root, and gives it the mode; the owner and
// group it leaves, as a test is not root. It reports whether name and args were
// that command.
func runHelperCommand(root, name string, args []string) (bool, error) {
	if name != "install" || args[0] != "-o" {
		return false, nil
	}
	mode, ok := map[string]os.FileMode{"4750": os.ModeSetuid | 0o750, "0755": 0o755}[args[5]]
	if !ok {
		return true, fmt.Errorf("the fake install gives the modes 4750 and 0755, not %s", args[5])
	}
	text, err := os.ReadFile(args[6])
	if err != nil {
		return true, err
	}
	to := filepath.Join(root, args[7])
	if err := os.WriteFile(to, text, 0o600); err != nil {
		return true, err
	}
	return true, os.Chmod(to, mode)
}

// helperCommand is the command install runs to write the fix helper from
// source, in group.
func helperCommand(group, source string) string {
	return "install -o root -g " + group + " -m 4750 " + source + " " + filepath.Join(filepath.Dir(HelperPath), "."+helperName+".new")
}

// helperFolderParent makes the folder that holds the fix helper's folder,
// and the folders above it, under root, each 0755, as a system has them:
// install makes the helper's folder itself.
func helperFolderParent(t *testing.T, root string) {
	t.Helper()
	parent := filepath.Dir(filepath.Dir(HelperPath))
	if err := os.MkdirAll(filepath.Join(root, parent), 0o755); err != nil {
		t.Fatal(err)
	}
	for dir := parent; dir != "/"; dir = filepath.Dir(dir) {
		if err := os.Chmod(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// checkHelperInstalled fails t unless the fix helper at HelperPath under
// root is a file that holds what binaryIn's does, with the mode 4750, in
// a folder of mode 0755, and the helper beside binary, its source, is as
// it was: plain, mode 0755.
func checkHelperInstalled(t *testing.T, root, binary string) {
	t.Helper()
	path := filepath.Join(root, HelperPath)
	text, err := os.ReadFile(path)
	if err != nil || string(text) != helperText {
		t.Errorf("%s holds %q (%v), want %q", HelperPath, text, err, helperText)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode() != os.ModeSetuid|0o750 {
		t.Errorf("%s: %v (%v), want a file, setuid 0750", HelperPath, info.Mode(), err)
	}
	if info, err := os.Stat(filepath.Dir(path)); err != nil || info.Mode() != fs.ModeDir|0o755 {
		t.Errorf("the folder of %s: %v (%v), want 0755", HelperPath, info.Mode(), err)
	}
	if info, err := os.Stat(helperOf(binary)); err != nil || info.Mode() != 0o755 {
		t.Errorf("the helper beside the binary: %v (%v), want it plain, 0755, as it was", info.Mode(), err)
	}
}

// Install refuses, before it runs anything, a folder of the fix helper, or
// one above it, that group or others may change: they could put another
// program where the daemon runs the helper. The refusal names the folder.
func TestInstallRefusesAHelperFolderOthersMayChange(t *testing.T) {
	dir := filepath.Dir(HelperPath)
	for _, tc := range []struct {
		folder string
		mode   fs.FileMode
	}{
		{dir, 0o775},
		{dir, 0o777 | fs.ModeSticky},
		{filepath.Dir(dir), 0o757},
	} {
		h := Host{Root: t.TempDir(), Run: func(context.Context, string, ...string) ([]byte, error) {
			t.Errorf("the refused Install ran a command")
			return nil, nil
		}}
		if err := os.Chmod(h.Root, 0o755); err != nil {
			t.Fatal(err)
		}
		helperFolderParent(t, h.Root)
		if err := os.MkdirAll(h.path(dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(h.path(tc.folder), tc.mode); err != nil {
			t.Fatal(err)
		}
		err := Install(context.Background(), h, binaryIn(t), "/srv/homestead")
		if err == nil || !strings.Contains(err.Error(), "directory "+tc.folder+" ") {
			t.Errorf("Install with %s of mode %v = %v, want it refused, naming the folder", tc.folder, tc.mode, err)
		}
		if _, err := os.Lstat(h.path(HelperPath)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the refused Install left %s: %v", HelperPath, err)
		}
	}
}

// checkHelperCleared fails t unless the fix helper at HelperPath under root
// is still there, as uninstall leaves it, with the mode 0755: no setuid
// bit.
func checkHelperCleared(t *testing.T, root string) {
	t.Helper()
	if info, err := os.Lstat(filepath.Join(root, HelperPath)); err != nil || info.Mode() != 0o755 {
		t.Errorf("%s after uninstall: %v (%v), want a file of mode 0755", HelperPath, info.Mode(), err)
	}
}

// An update takes the setuid bit off the helper it replaces, through the
// file it opened without following a link: a hard link to the old file, which
// on a Mac any user may make, keeps no setuid copy of it. It leaves nothing
// beside the helper, not even what an install that was killed left.
func TestInstallHelperClearsTheOldOne(t *testing.T) {
	root := t.TempDir()
	h := Host{Root: root, Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		if ok, err := runHelperCommand(root, name, args); ok {
			return nil, err
		}
		return nil, fmt.Errorf("the test runs no %s", name)
	}}
	path := h.path(HelperPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("old helper\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, os.ModeSetuid|0o750); err != nil {
		t.Fatal(err)
	}
	kept := h.path("/kept")
	if err := errors.Join(os.Link(path, kept), leaveNewHelper(h)); err != nil {
		t.Fatal(err)
	}
	binary := binaryIn(t)
	if err := h.installHelper(context.Background(), "homestead", helperOf(binary)); err != nil {
		t.Fatal(err)
	}
	checkHelperInstalled(t, root, binary)
	aloneInItsFolder(t, h)
	if info, err := os.Lstat(kept); err != nil || info.Mode() != clearedMode {
		t.Errorf("a hard link to the old helper: %v (%v), want mode %v, no setuid bit", info.Mode(), err, fs.FileMode(clearedMode))
	}
}

// leaveNewHelper leaves what an install that was killed does: the new helper,
// setuid, beside the old.
func leaveNewHelper(h Host) error {
	next := h.path(filepath.Join(filepath.Dir(HelperPath), "."+helperName+".new"))
	return errors.Join(os.WriteFile(next, []byte("new helper\n"), 0o600), os.Chmod(next, os.ModeSetuid|0o750))
}

// aloneInItsFolder fails t unless the helper is all that is in its folder.
func aloneInItsFolder(t *testing.T, h Host) {
	t.Helper()
	if list, err := os.ReadDir(h.path(filepath.Dir(HelperPath))); err != nil || len(list) != 1 || list[0].Name() != helperName {
		t.Errorf("the helper's folder holds %v, %v; want the helper alone", list, err)
	}
}

// A new helper that can't be written, or put in place, leaves the old one as
// it was, setuid, so that the daemon can have the install tried again; and one
// that uninstall cleared stays cleared. No new one is left beside it.
func TestInstallHelperKeepsTheOldOneIfItFails(t *testing.T) {
	for name, run := range map[string]func(h Host) error{
		"nothing is written": func(Host) error { return nil },
		"the disk is full":   func(h Host) error { return errors.Join(leaveNewHelper(h), errors.New("no space left")) },
		"another file is there now": func(h Host) error {
			return errors.Join(leaveNewHelper(h), os.Remove(h.path(HelperPath)), os.Mkdir(h.path(HelperPath), 0o755))
		},
	} {
		for _, mode := range []fs.FileMode{fs.ModeSetuid | 0o750, clearedMode} {
			h := Host{Root: t.TempDir()}
			h.Run = func(context.Context, string, ...string) ([]byte, error) { return nil, run(h) }
			path := h.path(HelperPath)
			if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte("old helper\n"), 0o600), os.Chmod(path, mode)); err != nil {
				t.Fatal(err)
			}
			if err := h.installHelper(context.Background(), "homestead", "/usr/local/bin/homestead-fix"); err == nil {
				t.Errorf("%s: installHelper = nil", name)
			}
			aloneInItsFolder(t, h)
			if info, err := os.Lstat(path); err != nil || !info.IsDir() && info.Mode() != mode {
				t.Errorf("%s: the old helper: %v, want mode %v", name, err, mode)
			}
		}
	}
}

// Uninstall takes the setuid bit off the helper it leaves, through the
// file it opens without following a symbolic link: a link there is an
// error that names the path, and its target keeps its mode. No helper is
// nothing to clear.
func TestClearHelper(t *testing.T) {
	h := Host{Root: t.TempDir()}
	path := h.path(HelperPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := h.clearHelper(); err != nil {
		t.Errorf("clearHelper with no helper = %v, want nil", err)
	}
	if err := os.WriteFile(path, []byte(helperText), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, os.ModeSetuid|0o750); err != nil {
		t.Fatal(err)
	}
	if err := h.clearHelper(); err != nil {
		t.Fatal(err)
	}
	checkHelperCleared(t, h.Root)

	target := h.path("/srv/media/tool")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, os.ModeSetuid|0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := h.clearHelper(); err == nil || !strings.Contains(err.Error(), HelperPath+" is a symbolic link") {
		t.Errorf("clearHelper on a symbolic link = %v, want an error naming %s", err, HelperPath)
	}
	if info, err := os.Stat(target); err != nil || info.Mode() != os.ModeSetuid|0o750 {
		t.Errorf("the link's target: %v (%v), want it as it was, setuid 0750", info.Mode(), err)
	}
}

// Install fails, before it runs anything, when the fix helper is not beside
// the homestead binary: the error names the path it looked at.
func TestInstallRefusesAMissingHelper(t *testing.T) {
	binary := binaryIn(t)
	if err := os.Remove(helperOf(binary)); err != nil {
		t.Fatal(err)
	}
	var ran []string
	h := Host{Root: t.TempDir(), Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		ran = append(ran, name)
		return nil, nil
	}}
	err := Install(context.Background(), h, binary, "/srv/homestead")
	if want := "service: " + helperOf(binary) + " is missing: "; err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Errorf("Install with no helper = %v, want an error starting %q", err, want)
	}
	if len(ran) != 0 {
		t.Errorf("the refused Install ran %q, want nothing", ran)
	}
}

// Install makes a copy of the helper setuid root, so it refuses one that
// group or others may write, as it does the binary.
func TestInstallRefusesAWritableHelper(t *testing.T) {
	binary := binaryIn(t)
	if err := os.Chmod(helperOf(binary), 0o775); err != nil {
		t.Fatal(err)
	}
	h := Host{Root: t.TempDir(), Run: func(context.Context, string, ...string) ([]byte, error) {
		t.Error("the refused Install ran a command")
		return nil, nil
	}}
	err := Install(context.Background(), h, binary, "/srv/homestead")
	if err == nil || !strings.Contains(err.Error(), "the homestead-fix binary "+helperOf(binary)+",") {
		t.Errorf("Install with a helper of mode 0775 = %v, want it refused, naming the helper", err)
	}
}

// Install and fix run the binary as root, so Install refuses one that group or others
// may write, or that lies in a directory they may write, where they could
// put another in its place: the error names the path. The checks are made
// on the binary alone (checkBinary).
func TestInstallRefusesAWritableBinary(t *testing.T) {
	if err := checkBinary("homestead", binaryIn(t)); err != nil {
		t.Fatalf("a binary only its owner may write, in such a directory, is refused: %v", err)
	}
	for _, mode := range []os.FileMode{0o775, 0o757} {
		path := binaryIn(t)
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if err := checkBinary("homestead", path); err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("a binary of mode %04o = %v, want it refused, naming %s", mode, err, path)
		}
	}
}

// Install makes the data directory as root, and acts on it by name, so it
// refuses one with a parent that anyone but root may add to: they could put
// something at its path between the check and the command. A sticky parent
// is no better, as anyone may add to it; a missing one install makes, root's.
func TestDataDirParentsMustBeRoots(t *testing.T) {
	h := Host{Root: t.TempDir()}
	if err := os.Chmod(h.Root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(h.path("/srv/data"), 0o755); err != nil {
		t.Fatal(err)
	}
	root := os.Geteuid() // what install runs as: in a test, the owner of every directory
	for _, dataDir := range []string{"/srv/data/homestead", "/srv/missing/homestead"} {
		if err := h.checkRootsOnly("the data directory", dataDir, root); err != nil {
			t.Errorf("the data directory %s, whose parents only their owner may change, is refused: %v", dataDir, err)
		}
	}
	for _, mode := range []os.FileMode{0o775, 0o757, 0o777 | os.ModeSticky} {
		for _, dir := range []string{"/srv/data", "/srv", "/"} {
			if err := os.Chmod(h.path(dir), mode); err != nil {
				t.Fatal(err)
			}
			if err := h.checkRootsOnly("the data directory", "/srv/data/homestead", root); err == nil || !strings.Contains(err.Error(), "directory "+dir+" ") {
				t.Errorf("the data directory in %s, of mode %v, = %v; want it refused, naming the directory", dir, mode, err)
			}
			if err := os.Chmod(h.path(dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := h.checkRootsOnly("the data directory", "/srv/data/homestead", root+1); err == nil || !strings.Contains(err.Error(), "directory /srv/data ") {
		t.Errorf("a data directory whose parent another user owns = %v; want it refused, naming the directory", err)
	}
}

// Every directory on the binary's path counts: whoever may rename one may
// put another tree, and another binary, in its place. A sticky directory,
// as /tmp, lets nobody rename or remove what they do not own, and passes.
func TestInstallRefusesABinaryInAWritableDirectory(t *testing.T) {
	for _, tc := range []struct {
		mode    os.FileMode
		refused bool
	}{{0o775, true}, {0o757, true}, {0o777, true}, {0o777 | os.ModeSticky, false}} {
		path := binaryIn(t)
		for _, dir := range []string{filepath.Dir(path), filepath.Dir(filepath.Dir(path))} {
			if err := os.Chmod(dir, tc.mode); err != nil {
				t.Fatal(err)
			}
			err := checkBinary("homestead", path)
			if refused := err != nil; refused != tc.refused || refused && !strings.Contains(err.Error(), dir+" ") {
				t.Errorf("a binary in %s, of mode %04o, = %v; want it refused %v, naming the directory", dir, tc.mode, err, tc.refused)
			}
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
}
