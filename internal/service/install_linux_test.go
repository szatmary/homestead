package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
	failAt   int // the number of the command that fails, from 1
	// before is called before each command, with its text.
	before func(command string)
	// running is what the homestead in BinDir held when the service last started.
	running string
	mu      sync.Mutex // guards what run changes: tests install twice at once
}

// fakeMachine is this system's, for the tests that every system runs.
type fakeMachine = fakeHost

// machineDataDir is the data directory that its account has.
const machineDataDir = dataDir

// newFakeMachine makes one that has the daemon's account.
func newFakeMachine(t *testing.T) *fakeMachine {
	return newFakeHost(t, "homestead:x:999:999::/var/lib/homestead:/usr/sbin/nologin\n")
}

func newFakeHost(t *testing.T, passwd string) *fakeHost {
	t.Helper()
	f := &fakeHost{t: t}
	f.Host = Host{Root: t.TempDir(), Run: f.run, Out: &f.out, Version: testVersion, ProgramVersion: fileVersion}
	// The root's mode, whatever the umask made it (0775 under the Pi's 002),
	// is a root directory's: Install checks the data directory's parents.
	if err := os.Chmod(f.Root, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"etc/systemd/system", "usr/sbin", "usr/local", "var/lib"} {
		if err := os.MkdirAll(f.path(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.write("/usr/sbin/nologin", "")
	f.write("/etc/passwd", "root:x:0:0:root:/root:/bin/bash\n"+passwd)
	f.write("/etc/group", "root:x:0:\n")
	return f
}

// add appends text to the file at path, which may not exist yet.
func (f *fakeHost) add(path, text string) {
	f.t.Helper()
	old, err := os.ReadFile(f.path(path))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		f.t.Fatal(err)
	}
	f.write(path, string(old)+text)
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

// run is the fake Run: useradd adds the account to /etc/passwd, groupadd
// the group to /etc/group, with the ID 990, usermod --add-subgids the
// account's line to /etc/subgid, install -d makes the directories, the
// commands that install the fix helper do (runHelperCommand), and
// systemctl answers is-active.
func (f *fakeHost) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	command := strings.Join(append([]string{name}, args...), " ")
	if f.before != nil {
		f.before(command)
	}
	if out, ok, err := runInstallCommand(ctx, f.Host, name, args); ok {
		return out, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, command)
	if len(f.commands) == f.failAt {
		return nil, errors.New("exit status 1")
	}
	if ok, err := runHelperCommand(f.Root, name, args); ok {
		return nil, err
	}
	switch {
	case name == "useradd":
		shell, home := args[slices.Index(args, "--shell")+1], args[slices.Index(args, "--home-dir")+1]
		f.write("/etc/passwd", f.read("/etc/passwd")+fmt.Sprintf("homestead:x:999:999::%s:%s\n", home, shell))
	case name == "groupadd":
		f.add("/etc/group", args[len(args)-1]+":x:990:\n")
	case name == "usermod" && args[0] == "--add-subgids":
		first, last, _ := strings.Cut(args[1], "-")
		if first != last {
			return nil, fmt.Errorf("the fake usermod adds one ID, not %s", args[1])
		}
		f.add("/etc/subgid", args[2]+":"+first+":1\n")
	case name == "install" && args[0] == "-d":
		for _, dir := range args[6:] {
			if err := os.MkdirAll(f.path(dir), 0o700); err != nil {
				return nil, err
			}
		}
	case name == "systemctl" && args[0] == "restart":
		text, err := os.ReadFile(f.path(installedBinary))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		f.running = string(text)
	case name == "systemctl" && args[0] == "is-active" && args[1] == updateUnit+".service":
		return []byte("inactive\n"), errors.New("exit status 3")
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
		"groupadd --system homestead-devices",
		"usermod --add-subgids 990-990 homestead",
		"install -d -m 0700 -o homestead -g homestead /var/lib/homestead",
		"loginctl enable-linger homestead",
		"systemctl is-active user@999.service",
		"systemctl is-active user@999.service",
		"systemctl is-active user@999.service",
		helperCommand("homestead", helperOf(binary)),
		"systemctl daemon-reload",
		"systemctl enable homestead.service",
		"systemctl restart homestead.service",
	}
	if !slices.Equal(f.commands, want) {
		t.Errorf("the commands were\n%s\nwant\n%s", strings.Join(f.commands, "\n"), strings.Join(want, "\n"))
	}
	checkHelperInstalled(t, f.Root, binary)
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
// again, copies the fix helper again, with its owner, group and mode, and
// always has systemd read its units, and restarts.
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
		helperCommand("homestead", helperOf(binary)),
		"systemctl daemon-reload",
		"systemctl enable homestead.service",
		"systemctl restart homestead.service",
	}
	if !slices.Equal(f.commands, want) {
		t.Errorf("the second install ran\n%s\nwant\n%s", strings.Join(f.commands, "\n"), strings.Join(want, "\n"))
	}
}

// A symbolic link where the helper goes is replaced by the helper, and
// what it leads to is left as it is: install never follows it.
func TestInstallReplacesALinkAtTheHelpersPath(t *testing.T) {
	f := newFakeHost(t, "")
	target := f.path("/srv/media/tool")
	if err := errors.Join(os.MkdirAll(filepath.Dir(target), 0o755), os.WriteFile(target, []byte("tool\n"), 0o644), os.Mkdir(f.path(filepath.Dir(HelperPath)), 0o755)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, f.path(HelperPath)); err != nil {
		t.Fatal(err)
	}
	binary := binaryIn(t)
	if err := Install(context.Background(), f.Host, binary, dataDir); err != nil {
		t.Fatal(err)
	}
	checkHelperInstalled(t, f.Root, binary)
	if text, err := os.ReadFile(target); err != nil || string(text) != "tool\n" {
		t.Errorf("the link's target holds %q (%v), want it as it was", text, err)
	}
}

// Install makes the device group unless /etc/group has it, and gives the
// account the group's ID in /etc/subgid unless a line there does, by the
// account's name or its UID. The account joins no group.
func TestInstallAddsDeviceGroup(t *testing.T) {
	for _, tc := range []struct {
		name, group, subgid string
		want                []string
	}{
		{"neither present", "", "", []string{"groupadd --system homestead-devices", "usermod --add-subgids 990-990 homestead"}},
		{"both present", "homestead-devices:x:990:\n", "homestead:100000:4194304\nhomestead:990:1\n", nil},
		{"a UID line counts", "homestead-devices:x:990:\n", "999:100000:4194304\n999:990:1\n", nil},
		{"a group without its line", "homestead-devices:x:990:\n", "homestead:100000:4194304\nhomestead:990:2\n", []string{"usermod --add-subgids 990-990 homestead"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeHost(t, "homestead:x:999:999::/var/lib/homestead:/usr/sbin/nologin\n")
			f.add("/etc/group", tc.group)
			f.add("/etc/subgid", tc.subgid)
			f.installed(t)
			var got []string
			for _, c := range f.commands {
				if strings.HasPrefix(c, "groupadd ") || strings.HasPrefix(c, "usermod ") {
					got = append(got, c)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("Install ran %q, want %q", got, tc.want)
			}
			if !strings.Contains(f.read("/etc/group"), "\nhomestead-devices:x:990:\n") {
				t.Errorf("/etc/group holds %q, want the device group", f.read("/etc/group"))
			}
		})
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
	checkHelperCleared(t, f.Root)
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

// updateCommand is the command that InstallUpdate has the homestead at program
// install itself with.
const updateCommand = "systemd-run --quiet --wait --collect --no-ask-password --unit=homestead-update" +
	" --setenv=PATH=/usr/sbin:/usr/bin:/sbin:/bin --property=RuntimeMaxSec=900 %s install --put --not-older-than %s"

// An update whose install systemd still runs, though the homestead-fix that
// started it is gone, keeps the folder it runs from, and no other starts. An
// answer that says nothing is an error.
func TestInstallUpdateWhileAnInstallRuns(t *testing.T) {
	for state, want := range map[string]string{"active": "another update runs", "deactivating": "another update runs", "unknown": "is-active", "": "is-active"} {
		h := newUpdatableHost(t)
		h.updateState = state
		runs := h.path(filepath.Join(BinDir, updatePrefix+"1"))
		if err := os.Mkdir(runs, 0o700); err != nil {
			t.Fatal(err)
		}
		err := h.InstallUpdate(context.Background(), t.TempDir(), testVersion, func() error { t.Error("it got ready"); return nil })
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("InstallUpdate while the unit is %q = %v, want %q", state, err, want)
		}
		if _, err := os.Stat(runs); err != nil {
			t.Errorf("the folder of the install that runs: %v", err)
		}
	}
}

// A unit with no one ExecStart line tells nothing of what the service runs.
func TestCheckUpdatableWantsOneExecStart(t *testing.T) {
	for _, text := range []string{"[Service]\n", "ExecStart=/usr/local/bin/homestead daemon\nExecStart=/opt/homestead daemon\n"} {
		h := newUpdatableHost(t)
		h.unit(t, text)
		if err := h.CheckUpdatable(context.Background(), os.Geteuid()); err == nil || !strings.Contains(err.Error(), "ExecStart lines, not one") {
			t.Errorf("CheckUpdatable with the unit %q = %v", text, err)
		}
	}
}

// An install that fails at any step is finished by the next: systemd has read
// the new unit, and restarts the service. The one step whose failure is no
// error is a question asked again, of whether the user manager runs.
func TestInstallAfterAFailureAtEachStep(t *testing.T) {
	old, now := binaryIn(t), binaryIn(t)
	installed := func(failAt int) *fakeHost {
		f := newFakeHost(t, "")
		if err := Install(context.Background(), f.Host, old, dataDir); err != nil {
			t.Fatal(err)
		}
		f.commands, f.failAt = nil, failAt
		return f
	}
	good := installed(0)
	if err := Install(context.Background(), good.Host, now, dataDir); err != nil {
		t.Fatal(err)
	}
	for step, command := range good.commands {
		f := installed(step + 1)
		if err := Install(context.Background(), f.Host, now, dataDir); err == nil && !strings.HasPrefix(command, "systemctl is-active") {
			t.Errorf("Install with %q failing = nil", command)
		}
		f.commands, f.failAt = nil, 0
		if err := Install(context.Background(), f.Host, now, dataDir); err != nil {
			t.Errorf("Install after %q failed: %v", command, err)
		}
		if want := []string{"systemctl daemon-reload", "systemctl enable homestead.service", "systemctl restart homestead.service"}; !slices.Equal(f.commands[len(f.commands)-3:], want) {
			t.Errorf("Install after %q failed ended with %q, want %q", command, f.commands[len(f.commands)-3:], want)
		}
		if !strings.Contains(f.read(unitPath), "ExecStart="+now+" ") {
			t.Errorf("after %q failed, the unit is\n%s", command, f.read(unitPath))
		}
		checkHelperInstalled(t, f.Root, now)
	}
}
