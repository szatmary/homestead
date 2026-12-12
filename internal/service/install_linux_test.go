package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

const dataDir = "/var/lib/homestead"

// fakeHost is a machine that Install runs on: a temporary root with the
// system's files that it reads, and a Run that records each command and
// answers it as a real system does.
type fakeHost struct {
	Host
	t        *testing.T
	commands []string
	out      bytes.Buffer
	notYet   int // is-active answers inactive this many times
}

func newFakeHost(t *testing.T, passwd string) *fakeHost {
	t.Helper()
	f := &fakeHost{t: t}
	f.Host = Host{Root: t.TempDir(), Run: f.run, Out: &f.out}
	// The root's mode, whatever the umask made it (0775 under the Pi's 002),
	// is a root directory's: Install checks the data directory's parents.
	if err := os.Chmod(f.Root, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"etc/systemd/system", "usr/sbin", "var/lib"} {
		if err := os.MkdirAll(f.path(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.write("/usr/sbin/nologin", "")
	f.write("/etc/passwd", "root:x:0:0:root:/root:/bin/bash\n"+passwd)
	return f
}

func (f *fakeHost) write(path, text string) {
	f.t.Helper()
	if err := os.WriteFile(f.path(path), []byte(text), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeHost) read(path string) string {
	f.t.Helper()
	text, err := os.ReadFile(f.path(path))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(text)
}

// run is the fake Run: useradd adds the account to /etc/passwd, install -d
// makes the directories, and systemctl answers is-active.
func (f *fakeHost) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.commands = append(f.commands, strings.Join(append([]string{name}, args...), " "))
	switch {
	case name == "useradd":
		shell, home := args[slices.Index(args, "--shell")+1], args[slices.Index(args, "--home-dir")+1]
		f.write("/etc/passwd", f.read("/etc/passwd")+fmt.Sprintf("homestead:x:999:999::%s:%s\n", home, shell))
	case name == "install" && args[0] == "-d":
		for _, dir := range args[6:] {
			if err := os.MkdirAll(f.path(dir), 0o700); err != nil {
				return nil, err
			}
		}
	case name == "systemctl" && args[0] == "is-active":
		if f.notYet > 0 {
			f.notYet--
			return []byte("inactive\n"), errors.New("exit status 3")
		}
		return []byte("active\n"), nil
	}
	return nil, nil
}

// install runs Install on f, with a binary that passes its checks.
func (f *fakeHost) install() error {
	return Install(context.Background(), f.Host, binaryIn(f.t), dataDir)
}

func (f *fakeHost) installed(t *testing.T) {
	t.Helper()
	if err := f.install(); err != nil {
		t.Fatal(err)
	}
}

// Install refuses a data directory with a parent that group or others may
// write, before it runs anything (checkDataDirParents).
func TestInstallRefusesADataDirectoryOthersMayReach(t *testing.T) {
	f := newFakeHost(t, "")
	if err := os.Chmod(f.path("/var/lib"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := f.install(); err == nil || !strings.Contains(err.Error(), "directory /var/lib ") {
		t.Errorf("Install with /var/lib 0777 = %v, want it refused, naming /var/lib", err)
	}
	if len(f.commands) != 0 {
		t.Errorf("the refused Install ran %q, want nothing", f.commands)
	}
}

const useradd = "useradd --system --add-subids-for-system -K SUB_UID_COUNT=4194304 -K SUB_GID_COUNT=4194304 --user-group --no-create-home --home-dir /var/lib/homestead --shell /usr/sbin/nologin homestead"

func TestInstallOnAFreshMachine(t *testing.T) {
	f := newFakeHost(t, "")
	f.notYet = 2
	binary := binaryIn(t)
	if err := Install(context.Background(), f.Host, binary, dataDir); err != nil {
		t.Fatal(err)
	}
	want := []string{
		useradd,
		"install -d -m 0700 -o homestead -g homestead /var/lib/homestead",
		"loginctl enable-linger homestead",
		"systemctl is-active user@999.service",
		"systemctl is-active user@999.service",
		"systemctl is-active user@999.service",
		"systemctl daemon-reload",
		"systemctl enable homestead.service",
		"systemctl restart homestead.service",
	}
	if !slices.Equal(f.commands, want) {
		t.Errorf("the commands were\n%s\nwant\n%s", strings.Join(f.commands, "\n"), strings.Join(want, "\n"))
	}
	golden, err := os.ReadFile("testdata/homestead.service")
	if err != nil {
		t.Fatal(err)
	}
	// The golden unit runs /usr/local/bin/homestead; this binary is elsewhere.
	wantUnit := strings.Replace(string(golden), "/usr/local/bin/homestead", binary, 1)
	if got := f.read(unitPath); got != wantUnit {
		t.Errorf("the unit is\n%s\nwant\n%s", got, wantUnit)
	}
}

// Running install again is how a node takes a new binary: it makes nothing
// again, reloads systemd only if the unit changed, and always restarts.
func TestInstallTwice(t *testing.T) {
	f := newFakeHost(t, "")
	binary := binaryIn(t)
	for range 2 {
		f.commands = nil
		if err := Install(context.Background(), f.Host, binary, dataDir); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		"loginctl enable-linger homestead",
		"systemctl is-active user@999.service",
		"systemctl enable homestead.service",
		"systemctl restart homestead.service",
	}
	if !slices.Equal(f.commands, want) {
		t.Errorf("the second install ran\n%s\nwant\n%s", strings.Join(f.commands, "\n"), strings.Join(want, "\n"))
	}
}

// Install lets the account's storage-client mount FUSE for other users, the
// containers' (user_allow_other in /etc/fuse.conf): it makes the file, 0644,
// if there is none, adds the line if only a commented one is there, and
// leaves a file that has it alone.
func TestInstallAllowsOtherFUSE(t *testing.T) {
	for _, tc := range []struct{ name, before, after string }{
		{"absent", "", "user_allow_other\n"},
		{"commented out", "# mount_max = 1000\n#user_allow_other", "# mount_max = 1000\n#user_allow_other\nuser_allow_other\n"},
		{"present", "mount_max = 1000\nuser_allow_other\n", "mount_max = 1000\nuser_allow_other\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeHost(t, "")
			if tc.before != "" {
				f.write(fuseConfPath, tc.before)
			}
			f.installed(t)
			if got := f.read(fuseConfPath); got != tc.after {
				t.Errorf("/etc/fuse.conf holds %q, want %q", got, tc.after)
			}
			if fi, err := os.Stat(f.path(fuseConfPath)); err != nil || fi.Mode().Perm() != 0o644 {
				t.Errorf("/etc/fuse.conf's mode: %v, %v; want 0644", fi.Mode().Perm(), err)
			}
		})
	}
}

// The account owns the data directory, so root never acts, by name, on a path
// in it: a symlink planted there is not followed, and no command names it.
func TestInstallLeavesAnExistingDataDirectoryAlone(t *testing.T) {
	f := newFakeHost(t, "homestead:x:999:999::/var/lib/homestead:/usr/sbin/nologin\n")
	trap := setSymlinkTrap(t, f.Host, dataDir)
	f.installed(t)
	trap.check(t, f.Host, f.commands)
}

// An account named homestead that Install did not make is not used: it may
// be a person's, with a login.
func TestInstallRefusesAnAccountItDidntMake(t *testing.T) {
	for name, passwd := range map[string]string{
		"an ordinary user":     "homestead:x:1001:1001::/var/lib/homestead:/bin/bash\n",
		"a shell that logs in": "homestead:x:998:998::/var/lib/homestead:/bin/sh\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeHost(t, passwd)
			err := f.install()
			if err == nil || !strings.Contains(err.Error(), "an account named homestead exists that homestead install didn't make (UID ") || !strings.Contains(err.Error(), "): remove or rename it") {
				t.Errorf("Install = %v, want the refusal", err)
			}
			if len(f.commands) != 0 {
				t.Errorf("ran %q, want nothing", f.commands)
			}
		})
	}
}

// An account that Install made with another data directory is not used for
// this one: the refusal names both.
func TestInstallRefusesAnAccountWithAnotherHome(t *testing.T) {
	f := newFakeHost(t, "homestead:x:998:998::/home/homestead:/usr/sbin/nologin\n")
	err := f.install()
	if err == nil || !strings.Contains(err.Error(), "the homestead account's home is /home/homestead, not the data directory /var/lib/homestead") {
		t.Errorf("Install = %v, want the refusal naming both", err)
	}
	if len(f.commands) != 0 {
		t.Errorf("ran %q, want nothing", f.commands)
	}
}

func TestInstallNamesAManagerThatDoesNotStart(t *testing.T) {
	f := newFakeHost(t, "")
	f.notYet = 1 << 30
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := Install(ctx, f.Host, binaryIn(t), dataDir)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Install = %v, want the context's error once it ends", err)
	}
}

// Uninstall names the account's home, which is the data directory install
// was given.
func TestUninstallSaysWhatItLeaves(t *testing.T) {
	f := newFakeHost(t, "")
	if err := Install(context.Background(), f.Host, binaryIn(t), "/srv/homestead"); err != nil {
		t.Fatal(err)
	}
	f.commands = nil
	if err := Uninstall(context.Background(), f.Host); err != nil {
		t.Fatal(err)
	}
	want := []string{"systemctl disable --now homestead.service", "systemctl daemon-reload"}
	if !slices.Equal(f.commands, want) {
		t.Errorf("the commands were %q, want %q", f.commands, want)
	}
	if _, err := os.Stat(f.path(unitPath)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the unit after uninstall: %v, want it gone", err)
	}
	for _, line := range []string{
		"sudo loginctl disable-linger homestead\n",
		"sudo userdel homestead\n",
		"sudo rm -rf --one-file-system /srv/homestead\n",
		"/dev/shm/libpod_rootless_lock_999",
		"/var/tmp/intermediate-mountpoint-999.0",
	} {
		if !strings.Contains(f.out.String(), line) {
			t.Errorf("uninstall printed %q, want it to say %q", f.out.String(), line)
		}
	}
}

// With no account, uninstall still stops the service and removes its unit;
// it then says the account is missing, so its home is unknown.
func TestUninstallWithNoAccount(t *testing.T) {
	f := newFakeHost(t, "")
	f.installed(t)
	f.write("/etc/passwd", "root:x:0:0:root:/root:/bin/bash\n")
	f.commands = nil
	err := Uninstall(context.Background(), f.Host)
	if err == nil || !strings.Contains(err.Error(), "homestead is not in /etc/passwd") {
		t.Errorf("Uninstall = %v, want it to name the missing account", err)
	}
	if want := []string{"systemctl disable --now homestead.service", "systemctl daemon-reload"}; !slices.Equal(f.commands, want) {
		t.Errorf("the commands were %q, want %q", f.commands, want)
	}
	if _, err := os.Stat(f.path(unitPath)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the unit after uninstall: %v, want it gone", err)
	}
}

func TestUninstallOfWhatIsNotInstalled(t *testing.T) {
	f := newFakeHost(t, "")
	err := Uninstall(context.Background(), f.Host)
	if err == nil || !strings.Contains(err.Error(), "not installed") || len(f.commands) != 0 {
		t.Errorf("Uninstall = %v, ran %q; want it to say the service is not installed, and run nothing", err, f.commands)
	}
}
