package service

import (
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
