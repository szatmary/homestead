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
	"time"
)

const macDataDir = "/Library/Application Support/Homestead"

// fakeMac is a Mac that Install runs on: a temporary root, and a Run that
// records each command, answers dscl from a table of accounts, and answers
// launchctl as launchd does.
type fakeMac struct {
	Host
	t          *testing.T
	commands   []string
	out        bytes.Buffer
	binary     string
	users      map[string]string // name to "id shell [home]"; the groups' IDs are the users'
	groups     map[string]int
	loaded     bool  // whether launchd has the daemon loaded
	bootoutErr error // what a bootout fails with, if not that the daemon is not loaded
	failAt     int   // the number of the command that fails, from 1
	known      int   // how many launchctl prints after a bootout still find the daemon
	// before is called before each command, with its text.
	before func(command string)
	// running is what the homestead in BinDir held when the service last started.
	running string
	mu      sync.Mutex // guards what run changes: tests install twice at once
}

// fakeMachine is this system's, for the tests that every system runs.
type fakeMachine = fakeMac

// machineDataDir is the data directory that its account has.
const machineDataDir = macDataDir

// newFakeMachine makes one that has the daemon's account.
func newFakeMachine(t *testing.T) *fakeMachine {
	shortenUnloadWait(t, time.Millisecond, 20*time.Millisecond)
	f := newFakeMac(t)
	f.users[macAccount] = macAccountLine
	return f
}

// exitStatus is the error of a command that exited with a status, as an
// *exec.ExitError is.
type exitStatus int

func (e exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitStatus) ExitCode() int { return int(e) }

func newFakeMac(t *testing.T) *fakeMac {
	t.Helper()
	f := &fakeMac{t: t, binary: binaryIn(t), users: map[string]string{}, groups: map[string]int{}}
	f.Host = Host{Root: t.TempDir(), Run: f.run, Out: &f.out, Version: testVersion, ProgramVersion: fileVersion}
	// The root's mode, whatever the umask made it, is a root directory's:
	// Install checks the data directory's parents.
	if err := os.Chmod(f.Root, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"Library/LaunchDaemons", "Library/Logs", "Library/Application Support", "var/db"} {
		if err := os.MkdirAll(f.path(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *fakeMac) run(ctx context.Context, name string, args ...string) ([]byte, error) {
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
		return []byte("it broke\n"), exitStatus(1)
	}
	if ok, err := runHelperCommand(f.Root, name, args); ok {
		return nil, err
	}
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
			return []byte("<dscl_cmd> DS Error: -14136 (eDSRecordNotFound)\n"), exitStatus(56)
		}
		value := strings.SplitN(v, " ", 3)[map[string]int{"UniqueID": 0, "UserShell": 1, "NFSHomeDirectory": 2}[args[3]]]
		if strings.Contains(value, " ") {
			return []byte(args[3] + ":\n " + value + "\n"), nil // as dscl prints a value with a space
		}
		return []byte(args[3] + ": " + value + "\n"), nil
	case name == "launchctl" && args[0] == "bootout":
		switch {
		case f.bootoutErr != nil:
			return []byte("Boot-out failed: 1: Operation not permitted\n"), f.bootoutErr
		case !f.loaded:
			return []byte("Boot-out failed: 3: No such process\n"), exitStatus(3)
		}
		f.loaded = false
	case name == "launchctl" && args[0] == "print":
		if f.loaded || f.known > 0 {
			f.known--
			return []byte("system/org.homestead.daemon = {\n}\n"), nil
		}
		return []byte("Could not find service \"org.homestead.daemon\" in domain for system\n"), exitStatus(113)
	case name == "launchctl" && args[0] == "bootstrap":
		if f.loaded {
			return []byte("Bootstrap failed: 5: Input/output error\n"), exitStatus(5)
		}
		text, err := os.ReadFile(f.path(installedBinary))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		f.running = string(text)
		f.loaded = true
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
		helperCommand("_homestead", helperOf(f.binary)),
		"launchctl bootout system/org.homestead.daemon",
		"launchctl bootstrap system /Library/LaunchDaemons/org.homestead.daemon.plist",
	}
	// The first command reads whether the account exists.
	if got := f.commands[1:]; !slices.Equal(got, want) {
		t.Errorf("the commands were\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	checkHelperInstalled(t, f.Root, f.binary)
}

// A symbolic link where the helper goes is replaced by the helper, and
// what it leads to is left as it is: install never follows it.
func TestInstallOnAMacReplacesALinkAtTheHelpersPath(t *testing.T) {
	f := newFakeMac(t)
	target := f.path("/Users/Shared/tool")
	if err := errors.Join(os.MkdirAll(filepath.Dir(target), 0o755), os.WriteFile(target, []byte("tool\n"), 0o644), os.Mkdir(f.path(filepath.Dir(HelperPath)), 0o755)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, f.path(HelperPath)); err != nil {
		t.Fatal(err)
	}
	f.install(t)
	checkHelperInstalled(t, f.Root, f.binary)
	if text, err := os.ReadFile(target); err != nil || string(text) != "tool\n" {
		t.Errorf("the link's target holds %q (%v), want it as it was", text, err)
	}
}

// macAccountLine is the _homestead account as Install makes it.
const macAccountLine = "250 /usr/bin/false " + macDataDir

func TestInstallOnAMacThatHasTheAccount(t *testing.T) {
	f := newFakeMac(t)
	f.users[macAccount] = macAccountLine
	f.install(t)
	for _, c := range f.commands {
		if strings.HasPrefix(c, "dscl . -create") {
			t.Errorf("ran %q, want no account made", c)
		}
	}
	// A second install boots the daemon out and loads it again, which
	// restarts it.
	f.commands = nil
	f.install(t)
	want := []string{
		"dscl . -read /Users/_homestead UniqueID",
		"dscl . -read /Users/_homestead UserShell",
		"dscl . -read /Users/_homestead NFSHomeDirectory",
		helperCommand("_homestead", helperOf(f.binary)),
		"launchctl bootout system/org.homestead.daemon",
		"launchctl print system/org.homestead.daemon",
		"launchctl bootstrap system /Library/LaunchDaemons/org.homestead.daemon.plist",
	}
	if !slices.Equal(f.commands, want) || !f.loaded {
		t.Errorf("the second install ran\n%s\nwant\n%s", strings.Join(f.commands, "\n"), strings.Join(want, "\n"))
	}
}

// launchd removes a job some time after bootout returns: install waits until
// it does not know the job, and only then bootstraps.
func TestInstallOnAMacWaitsForLaunchdToUnloadTheDaemon(t *testing.T) {
	shortenUnloadWait(t, time.Millisecond, time.Minute)
	f := newFakeMac(t)
	f.users[macAccount] = macAccountLine
	f.loaded, f.known = true, 3
	f.install(t)
	want := []string{
		"launchctl bootout system/org.homestead.daemon",
		"launchctl print system/org.homestead.daemon",
		"launchctl print system/org.homestead.daemon",
		"launchctl print system/org.homestead.daemon",
		"launchctl print system/org.homestead.daemon",
		"launchctl bootstrap system /Library/LaunchDaemons/org.homestead.daemon.plist",
	}
	var got []string
	for _, c := range f.commands {
		if strings.HasPrefix(c, "launchctl") {
			got = append(got, c)
		}
	}
	if !slices.Equal(got, want) || !f.loaded {
		t.Errorf("the launchctl commands were\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A bootout that exits "Operation now in progress", as of a daemon that
// takes a while to stop, is waited for as one that succeeded.
func TestInstallOnAMacWaitsForABootoutInProgress(t *testing.T) {
	shortenUnloadWait(t, time.Millisecond, time.Minute)
	f := newFakeMac(t)
	f.users[macAccount] = macAccountLine
	f.bootoutErr, f.known = exitStatus(36), 1
	f.install(t)
	want := []string{
		"launchctl bootout system/org.homestead.daemon",
		"launchctl print system/org.homestead.daemon",
		"launchctl print system/org.homestead.daemon",
		"launchctl bootstrap system /Library/LaunchDaemons/org.homestead.daemon.plist",
	}
	var got []string
	for _, c := range f.commands {
		if strings.HasPrefix(c, "launchctl") {
			got = append(got, c)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("the launchctl commands were\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A job that launchd never lets go is an error that names the label and the
// wait, and nothing is bootstrapped.
func TestInstallOnAMacFailsWhenLaunchdKeepsTheDaemon(t *testing.T) {
	shortenUnloadWait(t, time.Millisecond, 20*time.Millisecond)
	f := newFakeMac(t)
	f.users[macAccount] = macAccountLine
	f.loaded, f.known = true, 1<<30
	err := Install(context.Background(), f.Host, f.binary, macDataDir)
	if err == nil || !strings.Contains(err.Error(), "org.homestead.daemon is still loaded after 20ms") {
		t.Errorf("Install = %v, want the error naming the label and the wait", err)
	}
	for _, c := range f.commands {
		if strings.HasPrefix(c, "launchctl bootstrap") {
			t.Errorf("ran %q after launchd kept the daemon", c)
		}
	}
}

// The first install has nothing to wait for.
func TestInstallOnAMacThatHasNoDaemonLoadedDoesNotWait(t *testing.T) {
	f := newFakeMac(t)
	f.install(t)
	for _, c := range f.commands {
		if strings.HasPrefix(c, "launchctl print") {
			t.Errorf("ran %q, want no wait", c)
		}
	}
	if last := f.commands[len(f.commands)-1]; !strings.HasPrefix(last, "launchctl bootstrap") {
		t.Errorf("the last command was %q, want the bootstrap", last)
	}
}

func shortenUnloadWait(t *testing.T, poll, wait time.Duration) {
	t.Helper()
	oldPoll, oldWait := unloadPoll, unloadWait
	unloadPoll, unloadWait = poll, wait
	t.Cleanup(func() { unloadPoll, unloadWait = oldPoll, oldWait })
}

// A bootout that fails for any reason but that the daemon is not loaded
// stops install, before it loads anything.
func TestInstallOnAMacStopsAtABootoutThatFails(t *testing.T) {
	f := newFakeMac(t)
	f.users[macAccount] = macAccountLine
	f.bootoutErr = exitStatus(1)
	err := Install(context.Background(), f.Host, f.binary, macDataDir)
	if err == nil || !strings.Contains(err.Error(), "launchctl bootout system/org.homestead.daemon: exit status 1") {
		t.Errorf("Install = %v, want the bootout's error", err)
	}
	if last := f.commands[len(f.commands)-1]; last != "launchctl bootout system/org.homestead.daemon" {
		t.Errorf("ran %q after the bootout", last)
	}
}

// The account owns the data directory, so root never acts, by name, on a path
// in it: a symlink planted there is not followed, and no command names it.
func TestInstallOnAMacLeavesAnExistingDataDirectoryAlone(t *testing.T) {
	f := newFakeMac(t)
	f.users[macAccount] = macAccountLine
	trap := setSymlinkTrap(t, f.Host, macDataDir)
	f.install(t)
	trap.check(t, f.Host, f.commands)
}

// Install refuses a data directory with a parent that group or others may
// write, before it runs anything (checkDataDirParents).
func TestInstallOnAMacRefusesADataDirectoryOthersMayReach(t *testing.T) {
	f := newFakeMac(t)
	if err := os.Chmod(f.path("/Library/Application Support"), 0o775); err != nil {
		t.Fatal(err)
	}
	err := Install(context.Background(), f.Host, f.binary, macDataDir)
	if err == nil || !strings.Contains(err.Error(), "directory /Library/Application Support ") {
		t.Errorf("Install with /Library/Application Support 0775 = %v, want it refused, naming it", err)
	}
	if len(f.commands) != 0 {
		t.Errorf("the refused Install ran %q, want nothing", f.commands)
	}
}

func TestInstallRefusesAMacAccountWithAShell(t *testing.T) {
	f := newFakeMac(t)
	f.users[macAccount] = "250 /bin/zsh " + macDataDir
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

// An account that Install made with another data directory is not used for
// this one, as on Linux.
func TestInstallRefusesAMacAccountWithAnotherHome(t *testing.T) {
	f := newFakeMac(t)
	f.users[macAccount] = "250 /usr/bin/false /Users/Shared/Homestead"
	err := Install(context.Background(), f.Host, f.binary, macDataDir)
	if err == nil || !strings.Contains(err.Error(), "the _homestead account's home is /Users/Shared/Homestead, not the data directory /Library/Application Support/Homestead") {
		t.Errorf("Install = %v, want the refusal naming both", err)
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
	for _, line := range []string{"<key>UserName</key>\n\t<string>_homestead</string>", "<key>GroupName</key>\n\t<string>_homestead</string>", "<key>Umask</key>\n\t<integer>63</integer>", "/Library/Logs/Homestead/homestead.log", "/Library/Logs/Homestead/homestead.crash.log"} {
		if !strings.Contains(string(got), line) {
			t.Errorf("the plist lacks %q", line)
		}
	}
}

// With no account, uninstall still unloads the service and removes its
// plist; it then says it can't tell where the account's data is.
func TestUninstallOnAMacWithNoAccount(t *testing.T) {
	f := newFakeMac(t)
	f.users[macAccount] = macAccountLine
	f.install(t)
	delete(f.users, macAccount)
	err := Uninstall(context.Background(), f.Host)
	if err == nil || !strings.Contains(err.Error(), "NFSHomeDirectory of _homestead") {
		t.Errorf("Uninstall = %v, want it to name the account it can't read", err)
	}
	if f.loaded {
		t.Error("the service is still loaded")
	}
	if _, err := os.Stat(f.path(unitPath)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the plist after uninstall: %v, want it gone", err)
	}
}

// Uninstall names the account's home, which is the data directory, quoted
// for the shell.
func TestUninstallOnAMacSaysWhatItLeaves(t *testing.T) {
	f := newFakeMac(t)
	f.users[macAccount] = macAccountLine
	f.install(t)
	f.commands = nil
	if err := Uninstall(context.Background(), f.Host); err != nil {
		t.Fatal(err)
	}
	if want := []string{"launchctl bootout system/org.homestead.daemon", "launchctl print system/org.homestead.daemon", "dscl . -read /Users/_homestead NFSHomeDirectory"}; !slices.Equal(f.commands, want) {
		t.Errorf("the commands were %q, want %q", f.commands, want)
	}
	if _, err := os.Stat(f.path(unitPath)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the plist after uninstall: %v, want it gone", err)
	}
	checkHelperCleared(t, f.Root)
	for _, line := range []string{
		"sudo dscl . -delete /Users/_homestead\n",
		"sudo dscl . -delete /Groups/_homestead\n",
		"sudo rm -rf '/Library/Application Support/Homestead' /Library/Logs/Homestead\n",
	} {
		if !strings.Contains(f.out.String(), line) {
			t.Errorf("uninstall printed %q, want it to say %q", f.out.String(), line)
		}
	}
}

// updateCommand is the command that InstallUpdate has the homestead at program
// install itself with.
const updateCommand = "%s install --put --not-older-than %s"

// A bootstrap that fails because another install has loaded the daemon since
// this one booted it out is no failure: the daemon runs the programs there now.
// Any other is.
func TestInstallOnAMacAsAnotherLoadsTheDaemon(t *testing.T) {
	f := newFakeMachine(t)
	f.before = func(command string) {
		if strings.HasPrefix(command, "launchctl bootstrap ") {
			f.loaded = true
		}
	}
	f.install(t)
}

// An install that fails at any step makes no account again, and is finished
// by the next, which leaves the daemon loaded, and so running.
func TestInstallAfterAFailureAtEachStep(t *testing.T) {
	installed := func(failAt int) *fakeMac {
		f := newFakeMac(t)
		f.users[macAccount] = macAccountLine
		f.install(t)
		f.commands, f.failAt = nil, failAt
		return f
	}
	good := installed(0)
	good.install(t)
	for step, command := range good.commands {
		f := installed(step + 1)
		if err := Install(context.Background(), f.Host, f.binary, macDataDir); err == nil {
			t.Errorf("Install with %q failing = nil", command)
		}
		if slices.ContainsFunc(f.commands, func(c string) bool { return strings.HasPrefix(c, "dscl . -create") }) {
			t.Errorf("with %q failing, it made the account again: %q", command, f.commands)
		}
		f.commands, f.failAt = nil, 0
		f.install(t)
		if last := f.commands[len(f.commands)-1]; !f.loaded || !strings.HasPrefix(last, "launchctl bootstrap ") {
			t.Errorf("after %q failed, the daemon is loaded: %v; the last command was %q", command, f.loaded, last)
		}
		checkHelperInstalled(t, f.Root, f.binary)
	}
}
