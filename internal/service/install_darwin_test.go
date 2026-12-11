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
	"testing"
)

const macDataDir = "/Library/Application Support/Homestead"

// fakeMac is a Mac that Install runs on: a temporary root, and a Run that
// records each command and answers dscl from a table of accounts.
type fakeMac struct {
	Host
	t        *testing.T
	commands []string
	out      bytes.Buffer
	binary   string
	users    map[string]string // name to "id shell"; the groups' IDs are the users'
	groups   map[string]int
}

func newFakeMac(t *testing.T) *fakeMac {
	t.Helper()
	f := &fakeMac{t: t, binary: binaryIn(t), users: map[string]string{}, groups: map[string]int{}}
	f.Host = Host{Root: t.TempDir(), Run: f.run, Out: &f.out}
	for _, dir := range []string{"Library/LaunchDaemons", "Library/Logs", "Library/Application Support"} {
		if err := os.MkdirAll(f.path(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *fakeMac) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.commands = append(f.commands, strings.Join(append([]string{name}, args...), " "))
	switch {
	case name == "dscl" && args[1] == "-list" && args[2] == "/Users":
		var out string
		for user, v := range f.users {
			out += fmt.Sprintf("%s    %s\n", user, strings.Fields(v)[0])
		}
		return []byte(out), nil
	case name == "dscl" && args[1] == "-list":
		var out string
		for group, id := range f.groups {
			out += fmt.Sprintf("%s    %d\n", group, id)
		}
		return []byte(out), nil
	case name == "dscl" && args[1] == "-read":
		v, ok := f.users[filepath.Base(args[2])]
		if !ok {
			return []byte("<dscl_cmd> DS Error: -14136 (eDSRecordNotFound)\n"), errors.New("exit status 56")
		}
		if args[3] == "UserShell" {
			return []byte("UserShell: " + strings.Fields(v)[1] + "\n"), nil
		}
		return []byte("UniqueID: " + strings.Fields(v)[0] + "\n"), nil
	case name == "install" && args[0] == "-d":
		for _, dir := range args[6:] {
			if err := os.MkdirAll(f.path(dir), 0o700); err != nil {
				return nil, err
			}
		}
	}
	return nil, nil
}

func (f *fakeMac) install(t *testing.T) {
	t.Helper()
	if err := Install(context.Background(), f.Host, f.binary, macDataDir); err != nil {
		t.Fatal(err)
	}
}

func TestInstallCreatesTheMacAccount(t *testing.T) {
	f := newFakeMac(t)
	f.users["root"], f.users["daemon"], f.users["_amavisd"], f.users["person"] = "0 /bin/sh", "1 /usr/bin/false", "200 /usr/bin/false", "501 /bin/zsh"
	f.groups["wheel"], f.groups["_lp"], f.groups["staff"] = 0, 201, 20
	f.users["_other"] = "202 /usr/bin/false"
	f.install(t)
	want := []string{
		"dscl . -list /Users UniqueID",
		"dscl . -list /Groups PrimaryGroupID",
		"dscl . -create /Groups/_homestead",
		"dscl . -create /Groups/_homestead PrimaryGroupID 203",
		"dscl . -create /Groups/_homestead RealName Homestead",
		"dscl . -create /Users/_homestead",
		"dscl . -create /Users/_homestead UniqueID 203",
		"dscl . -create /Users/_homestead PrimaryGroupID 203",
		"dscl . -create /Users/_homestead UserShell /usr/bin/false",
		"dscl . -create /Users/_homestead NFSHomeDirectory /Library/Application Support/Homestead",
		"dscl . -create /Users/_homestead RealName Homestead",
		"dscl . -create /Users/_homestead IsHidden 1",
		"dscl . -create /Users/_homestead Password *",
		"install -d -m 0700 -o _homestead -g _homestead /Library/Application Support/Homestead /Library/Logs/Homestead",
		"launchctl bootout system/org.homestead.daemon",
		"launchctl bootstrap system /Library/LaunchDaemons/org.homestead.daemon.plist",
	}
	// The first command reads whether the account exists.
	if got := f.commands[1:]; !slices.Equal(got, want) {
		t.Errorf("the commands were\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestInstallOnAMacThatHasTheAccount(t *testing.T) {
	f := newFakeMac(t)
	f.users[macAccount] = "250 /usr/bin/false"
	f.install(t)
	for _, c := range f.commands {
		if strings.HasPrefix(c, "dscl . -create") {
			t.Errorf("ran %q, want no account made", c)
		}
	}
	// A second install restarts the daemon, and loads nothing again.
	f.commands = nil
	f.install(t)
	if want := []string{"dscl . -read /Users/_homestead UniqueID", "dscl . -read /Users/_homestead UserShell", "launchctl kickstart -k system/org.homestead.daemon"}; !slices.Equal(f.commands, want) {
		t.Errorf("the second install ran\n%s\nwant\n%s", strings.Join(f.commands, "\n"), strings.Join(want, "\n"))
	}
}

// The account owns the data directory, so root never acts, by name, on a path
// in it: a symlink planted there is not followed, and no command names it.
func TestInstallOnAMacLeavesAnExistingDataDirectoryAlone(t *testing.T) {
	f := newFakeMac(t)
	f.users[macAccount] = "250 /usr/bin/false"
	trap := setSymlinkTrap(t, f.Host, macDataDir)
	f.install(t)
	trap.check(t, f.Host, f.commands)
}

func TestInstallRefusesAMacAccountWithAShell(t *testing.T) {
	f := newFakeMac(t)
	f.users[macAccount] = "250 /bin/zsh"
	err := Install(context.Background(), f.Host, f.binary, macDataDir)
	if err == nil || !strings.Contains(err.Error(), "an account named _homestead exists that homestead install didn't make (shell /bin/zsh): remove or rename it") {
		t.Errorf("Install = %v, want the refusal", err)
	}
	for _, c := range f.commands {
		if !strings.HasPrefix(c, "dscl . -read") {
			t.Errorf("ran %q after the refusal", c)
		}
	}
}

func TestPlistContents(t *testing.T) {
	want, err := os.ReadFile("testdata/org.homestead.daemon.plist")
	if err != nil {
		t.Fatal(err)
	}
	f := newFakeMac(t)
	if err := Install(context.Background(), f.Host, f.binary, macDataDir); err != nil {
		t.Fatal(err)
	}
	wantPlist := strings.Replace(string(want), "/usr/local/bin/homestead", f.binary, 1)
	got, err := os.ReadFile(f.path(unitPath))
	if err != nil || string(got) != wantPlist {
		t.Errorf("the plist is\n%s\n(%v), want\n%s", got, err, wantPlist)
	}
	for _, line := range []string{"<key>UserName</key>\n\t<string>_homestead</string>", "<key>GroupName</key>\n\t<string>_homestead</string>", "/Library/Logs/Homestead/homestead.log", "/Library/Logs/Homestead/homestead.crash.log"} {
		if !strings.Contains(string(got), line) {
			t.Errorf("the plist lacks %q", line)
		}
	}
}

func TestUninstallOnAMacSaysWhatItLeaves(t *testing.T) {
	f := newFakeMac(t)
	f.install(t)
	f.commands = nil
	if err := Uninstall(context.Background(), f.Host, macDataDir); err != nil {
		t.Fatal(err)
	}
	if want := []string{"launchctl bootout system/org.homestead.daemon"}; !slices.Equal(f.commands, want) {
		t.Errorf("the commands were %q, want %q", f.commands, want)
	}
	if _, err := os.Stat(f.path(unitPath)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the plist after uninstall: %v, want it gone", err)
	}
	for _, line := range []string{
		"sudo dscl . -delete /Users/_homestead\n",
		"sudo dscl . -delete /Groups/_homestead\n",
		"sudo rm -rf /Library/Application Support/Homestead /Library/Logs/Homestead\n",
	} {
		if !strings.Contains(f.out.String(), line) {
			t.Errorf("uninstall printed %q, want it to say %q", f.out.String(), line)
		}
	}
}
