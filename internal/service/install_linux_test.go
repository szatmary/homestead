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
		"install -d -m 0700 -o homestead -g homestead /var/lib/homestead /var/lib/homestead/.config /var/lib/homestead/.config/containers",
		"chown homestead:homestead /var/lib/homestead/.config/containers/containers.conf",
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
	const conf = "/var/lib/homestead/.config/containers/containers.conf"
	if got := f.read(conf); got != "# Written by homestead install.\n[containers]\nlog_driver = \"k8s-file\"\nlog_size_max = 1048576\n" {
		t.Errorf("containers.conf is %q", got)
	}
	if info, err := os.Stat(f.path(conf)); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("containers.conf: %v, %v; want mode 0600", info, err)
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

// An account named homestead that Install did not make is not used: it may
// be a person's, with a login.
func TestInstallRefusesAnAccountItDidntMake(t *testing.T) {
	for name, passwd := range map[string]string{
		"an ordinary user":     "homestead:x:1001:1001::/home/homestead:/bin/bash\n",
		"another home":         "homestead:x:998:998::/home/homestead:/usr/sbin/nologin\n",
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

func TestUninstallSaysWhatItLeaves(t *testing.T) {
	f := newFakeHost(t, "")
	f.installed(t)
	f.commands = nil
	if err := Uninstall(context.Background(), f.Host, dataDir); err != nil {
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
		"sudo rm -rf /var/lib/homestead\n",
		"/dev/shm/libpod_rootless_lock_999",
		"/var/tmp/intermediate-mountpoint-999.0",
	} {
		if !strings.Contains(f.out.String(), line) {
			t.Errorf("uninstall printed %q, want it to say %q", f.out.String(), line)
		}
	}
}

func TestUninstallOfWhatIsNotInstalled(t *testing.T) {
	f := newFakeHost(t, "")
	err := Uninstall(context.Background(), f.Host, dataDir)
	if err == nil || !strings.Contains(err.Error(), "not installed") || len(f.commands) != 0 {
		t.Errorf("Uninstall = %v, ran %q; want it to say the service is not installed, and run nothing", err, f.commands)
	}
}
