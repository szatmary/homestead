package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/szatmary/homestead/internal/service"
)

// fakeProcess is a process that start reads and changes: it records each
// change, and each look up of the account.
type fakeProcess struct {
	euid, uid  int
	account    int // the account's user ID
	accountErr error
	calls      []string
}

func (p *fakeProcess) Geteuid() int { return p.euid }
func (p *fakeProcess) Getuid() int  { return p.uid }

func (p *fakeProcess) AccountUID() (int, error) {
	p.calls = append(p.calls, "look up the account")
	return p.account, p.accountErr
}

func (p *fakeProcess) BecomeRoot() error {
	p.calls = append(p.calls, "become root")
	return nil
}

func (p *fakeProcess) DropInherited() error {
	p.calls = append(p.calls, "drop what the caller passed on")
	return nil
}

func (p *fakeProcess) SetEnviron(env []string) error {
	p.calls = append(p.calls, "environ "+strings.Join(env, " "))
	return nil
}

func (p *fakeProcess) Chdir(dir string) error {
	p.calls = append(p.calls, "chdir "+dir)
	return nil
}

func (p *fakeProcess) Umask(mask int) { p.calls = append(p.calls, fmt.Sprintf("umask %03o", mask)) }

func (p *fakeProcess) NullStdin() error {
	p.calls = append(p.calls, "stdin /dev/null")
	return nil
}

// The account's user ID, and a person's, in these tests.
const (
	accountUID = 990
	personUID  = 1001
)

// startsRoot are the changes start makes, in order, once it lets a caller
// run the helper.
var startsRoot = []string{
	"become root",
	"drop what the caller passed on",
	"environ PATH=/usr/sbin:/usr/bin:/sbin:/bin HOME=/root LANG=C",
	"chdir /",
	"umask 022",
	"stdin /dev/null",
}

// A helper that isn't setuid root refuses at once, and changes nothing.
func TestStartRefusesWithoutSetuidRoot(t *testing.T) {
	p := &fakeProcess{euid: accountUID, uid: accountUID, account: accountUID}
	err := start(nil, p)
	if err == nil || err.Error() != "not setuid root" {
		t.Errorf("start with the effective user ID %d = %v, want %q", accountUID, err, "not setuid root")
	}
	if len(p.calls) != 0 {
		t.Errorf("start did %q, want nothing", p.calls)
	}
}

// A caller other than root and the daemon's account is refused, and
// nothing changes: the file's mode stops them first, and this is the second
// check.
func TestStartRefusesAnotherAccount(t *testing.T) {
	p := &fakeProcess{euid: 0, uid: personUID, account: accountUID}
	err := start(nil, p)
	if err == nil || err.Error() != "not the homestead account" {
		t.Errorf("start by the user ID %d = %v, want %q", personUID, err, "not the homestead account")
	}
	if want := []string{"look up the account"}; !slices.Equal(p.calls, want) {
		t.Errorf("start did %q, want %q", p.calls, want)
	}
}

// An account that can't be found is an error that names it, and nothing
// changes.
func TestStartNamesAnAccountItCantFind(t *testing.T) {
	p := &fakeProcess{euid: 0, uid: personUID, accountErr: errors.New("no such account")}
	err := start(nil, p)
	if want := "find the " + service.Account + " account: no such account"; err == nil || err.Error() != want {
		t.Errorf("start = %v, want %q", err, want)
	}
	if want := []string{"look up the account"}; !slices.Equal(p.calls, want) {
		t.Errorf("start did %q, want %q", p.calls, want)
	}
}

// The daemon's account, and root, may run the helper: start makes the
// process full root, drops what its caller passed on, and puts it in the
// fixed environment, at /, with the umask 022 and stdin from /dev/null, in
// that order.
func TestStartMakesTheProcessRoot(t *testing.T) {
	for _, tc := range []struct {
		name string
		uid  int
		want []string
	}{
		{"the account", accountUID, append([]string{"look up the account"}, startsRoot...)},
		{"root", 0, startsRoot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &fakeProcess{euid: 0, uid: tc.uid, account: accountUID}
			if err := start(nil, p); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(p.calls, tc.want) {
				t.Errorf("start did\n%s\nwant\n%s", strings.Join(p.calls, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// The helper takes no argument, not even the fix's --yes.
func TestStartRefusesAnArgument(t *testing.T) {
	p := &fakeProcess{euid: 0, uid: accountUID, account: accountUID}
	err := start([]string{"--yes"}, p)
	if want := `takes no argument, and was given "--yes"`; err == nil || err.Error() != want {
		t.Errorf("start with --yes = %v, want %q", err, want)
	}
}

// The environment the helper runs in is environ, whole: nothing of its
// caller's is left.
func TestSetEnvironReplacesTheEnvironment(t *testing.T) {
	before := os.Environ()
	t.Cleanup(func() {
		os.Clearenv()
		for _, kv := range before {
			key, value, _ := strings.Cut(kv, "=")
			if err := os.Setenv(key, value); err != nil {
				t.Error(err)
			}
		}
	})
	for key, value := range map[string]string{"LD_PRELOAD": "/srv/media/evil.so", "PATH": "/tmp", "GODEBUG": "execerrdot=0", "HOME": "/home/nuc-office"} {
		if err := os.Setenv(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := (system{}).SetEnviron(environ); err != nil {
		t.Fatal(err)
	}
	got, want := os.Environ(), slices.Clone(environ)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the environment is %q, want %q", got, want)
	}
}
