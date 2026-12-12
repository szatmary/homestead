package service

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

// binaryIn makes a homestead binary in a directory of its own inside a
// fresh temporary directory, and returns its path. It sets the mode of each
// path the test made, 0755, whatever the umask made it (0775 under the
// umask 002 of the Pi's user): the binary, its directory, and the
// directories from t.TempDir() up to os.TempDir(), which the testing package
// made for the test. os.TempDir() and the directories above it, which the
// test does not own, are left as they are: on Linux, /tmp, which is sticky,
// and on macOS, $TMPDIR, which only its user may write, under directories
// that only root may.
func binaryIn(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "bin")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "homestead")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	made := []string{path, dir}
	for d := tmp; d != filepath.Clean(os.TempDir()); d = filepath.Dir(d) {
		if d == filepath.Dir(d) {
			t.Fatalf("t.TempDir(), %s, is not inside os.TempDir(), %s", tmp, os.TempDir())
		}
		made = append(made, d)
	}
	for _, p := range made {
		if err := os.Chmod(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// Install and fix run the binary as root, so Install refuses one that group or others
// may write, or that lies in a directory they may write, where they could
// put another in its place: the error names the path. The checks are made
// on the binary alone (checkBinary).
func TestInstallRefusesAWritableBinary(t *testing.T) {
	if err := checkBinary(binaryIn(t)); err != nil {
		t.Fatalf("a binary only its owner may write, in such a directory, is refused: %v", err)
	}
	for _, mode := range []os.FileMode{0o775, 0o757} {
		path := binaryIn(t)
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if err := checkBinary(path); err == nil || !strings.Contains(err.Error(), path) {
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
		if err := h.checkDataDirParents(dataDir, root); err != nil {
			t.Errorf("the data directory %s, whose parents only their owner may change, is refused: %v", dataDir, err)
		}
	}
	for _, mode := range []os.FileMode{0o775, 0o757, 0o777 | os.ModeSticky} {
		for _, dir := range []string{"/srv/data", "/srv", "/"} {
			if err := os.Chmod(h.path(dir), mode); err != nil {
				t.Fatal(err)
			}
			if err := h.checkDataDirParents("/srv/data/homestead", root); err == nil || !strings.Contains(err.Error(), "directory "+dir+" ") {
				t.Errorf("the data directory in %s, of mode %v, = %v; want it refused, naming the directory", dir, mode, err)
			}
			if err := os.Chmod(h.path(dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := h.checkDataDirParents("/srv/data/homestead", root+1); err == nil || !strings.Contains(err.Error(), "directory /srv/data ") {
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
			err := checkBinary(path)
			if refused := err != nil; refused != tc.refused || refused && !strings.Contains(err.Error(), dir+" ") {
				t.Errorf("a binary in %s, of mode %04o, = %v; want it refused %v, naming the directory", dir, tc.mode, err, tc.refused)
			}
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
}
