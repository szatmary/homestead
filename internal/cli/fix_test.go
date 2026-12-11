package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
)

const (
	debian12 = "ID=debian\nVERSION_ID=\"12\"\n"
	debian13 = "ID=debian\nVERSION_ID=\"13\"\n"
)

// machine is the machine that a test runs homestead fix on.
type machine struct {
	files    map[string]string // by path
	programs []string          // the programs on the PATH
	ran      []string          // the commands run, as shown
	failing  string            // the command, as shown, that fails
}

func (m *machine) setUp(u *user, root, terminal bool) {
	u.env.Linux, u.env.Root, u.env.IsTerminal = true, root, terminal
	u.env.ReadFile = func(path string) ([]byte, error) {
		text, ok := m.files[path]
		if !ok {
			return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
		}
		return []byte(text), nil
	}
	u.env.LookPath = func(program string) (string, error) {
		for _, p := range m.programs {
			if p == program {
				return "/usr/bin/" + p, nil
			}
		}
		return "", errors.New("not found")
	}
	u.env.Run = func(_ context.Context, args []string, out io.Writer) error {
		shown := strings.Join(args, " ")
		m.ran = append(m.ran, shown)
		fmt.Fprintf(out, "output of %s\n", args[0])
		if shown == m.failing {
			return errors.New("exit status 100")
		}
		return nil
	}
}

const (
	osRelease = "/etc/os-release"
	portStart = "/proc/sys/net/ipv4/ip_unprivileged_port_start"
)

var (
	installPodman  = []string{"apt-get update", "env DEBIAN_FRONTEND=noninteractive apt-get install -y podman"}
	installUidmap  = []string{"apt-get update", "env DEBIAN_FRONTEND=noninteractive apt-get install -y uidmap"}
	lowerPort80    = []string{"sh -c printf 'net.ipv4.ip_unprivileged_port_start = 80\\n' > /etc/sysctl.d/60-homestead.conf", "sysctl -w net.ipv4.ip_unprivileged_port_start=80"}
	everythingHere = func() *machine {
		return &machine{files: map[string]string{osRelease: debian13, portStart: "1024\n"}, programs: []string{"podman", "newuidmap"}}
	}
)

func fixUser(t *testing.T, m *machine, ports []uint32, root, terminal bool) *user {
	u := userOn(t, stubDaemon(t, stubLocal{ports: ports}))
	m.setUp(u, root, terminal)
	return u
}

func TestFixNeedsRoot(t *testing.T) {
	m := everythingHere()
	r := fixUser(t, m, nil, false, true).run("", "fix")
	if r.code != 1 || r.stderr != "homestead: homestead fix needs root: run sudo homestead fix\n" || r.stdout != "" {
		t.Errorf("homestead fix as an ordinary user = %v, want exit 1 saying it needs root", r)
	}
}

// On a system that is not Linux, nothing that fix knows of can be wrong: it
// looks at nothing.
func TestFixOnASystemThatIsNotLinux(t *testing.T) {
	m := &machine{} // nothing installed, no os-release
	u := fixUser(t, m, []uint32{80}, true, true)
	u.env.Linux = false
	r := u.run("y\n", "fix")
	if r.code != 0 || r.stdout != "Nothing to fix on this machine.\n" || len(m.ran) != 0 {
		t.Errorf("homestead fix = %v, ran %q; want exit 0, only that nothing is to fix", r, m.ran)
	}
}

// A Linux with no /etc/os-release is a system fix has no command for, as in
// the Doctor.
func TestFixOnAnUnknownLinux(t *testing.T) {
	m := &machine{files: map[string]string{portStart: "1024\n"}, programs: []string{"newuidmap"}}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	want := "Podman: podman is not installed\n  no command for this system: install it yourself\n"
	if r.code != 1 || r.stdout != want || len(m.ran) != 0 {
		t.Errorf("homestead fix = %v, ran %q; want exit 1 printing %q", r, m.ran, want)
	}
}

func TestFixWithNothingToFix(t *testing.T) {
	m := everythingHere()
	r := fixUser(t, m, []uint32{8088}, true, true).run("", "fix")
	if r.code != 0 || r.stdout != "Nothing to fix on this machine.\n" || len(m.ran) != 0 {
		t.Errorf("homestead fix = %v, ran %q; want exit 0, only that nothing is to fix, nothing run", r, m.ran)
	}
}

func TestFixShowsThenRunsTheCommandsOnYes(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian13, portStart: "1024\n"}, programs: []string{"newuidmap"}}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	want := "Podman: podman is not installed\n  apt-get update\n  env DEBIAN_FRONTEND=noninteractive apt-get install -y podman\nRun these? [y/N] "
	if r.code != 0 || !strings.HasPrefix(r.stdout, want) {
		t.Errorf("homestead fix = %v, want exit 0 starting %q", r, want)
	}
	if strings.Join(m.ran, "|") != strings.Join(installPodman, "|") {
		t.Errorf("ran %q, want %q in order", m.ran, installPodman)
	}
	wantIn(t, "the output", r.stdout, "output of apt-get", "output of env")
}

func TestFixRunsNothingOnNo(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian13}, programs: []string{"newuidmap"}}
	for _, answer := range []string{"n\n", "\n", ""} {
		m.ran = nil
		r := fixUser(t, m, nil, true, true).run(answer, "fix")
		if len(m.ran) != 0 || r.code == 2 {
			t.Errorf("answered %q: %v, ran %q; want nothing run", answer, r, m.ran)
		}
	}
}

func TestFixRunsNothingWithNoTerminal(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian13}, programs: []string{"newuidmap"}}
	r := fixUser(t, m, nil, true, false).run("y\n", "fix")
	if r.code != 1 || len(m.ran) != 0 || !strings.HasSuffix(r.stdout, "No terminal to confirm on, so nothing was run.\n") || r.stderr != "" {
		t.Errorf("homestead fix = %v, ran %q; want exit 1, nothing run, saying there is no terminal", r, m.ran)
	}
	wantIn(t, "the output", r.stdout, "apt-get install -y podman")
}

func TestFixLowersTheLowestLowPort(t *testing.T) {
	m := everythingHere()
	r := fixUser(t, m, []uint32{8088, 443, 80}, true, true).run("y\n", "fix")
	if r.code != 0 || strings.Join(m.ran, "|") != strings.Join(lowerPort80, "|") {
		t.Errorf("homestead fix = %v, ran %q; want the two commands for port 80", r, m.ran)
	}
	wantIn(t, "the output", r.stdout, "Low ports: port 80 is below 1024, the lowest a process without root may listen on; the change applies to every account\n")
}

// A limit someone raised above 1024 leaves ports that fix may not lower it to:
// it says so, and runs the other fixes.
func TestFixSkipsAPortAbove1023(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian13, portStart: "2000\n"}, programs: []string{"newuidmap"}}
	r := fixUser(t, m, []uint32{1500, 8088}, true, true).run("y\n", "fix")
	if r.code != 0 || strings.Join(m.ran, "|") != strings.Join(installPodman, "|") {
		t.Errorf("homestead fix = %v, ran %q; want the Podman fix run", r, m.ran)
	}
	wantIn(t, "the output", r.stdout, "Low ports: port 1500 is below 2000, the lowest a process without root may listen on; the change applies to every account\n  above 1023: lower the limit yourself\n")
}

func TestFixLeavesPortsAboveTheStartAlone(t *testing.T) {
	m := everythingHere()
	m.files[portStart] = "80\n"
	r := fixUser(t, m, []uint32{80, 8088}, true, true).run("", "fix")
	if r.stdout != "Nothing to fix on this machine.\n" {
		t.Errorf("homestead fix = %v, want nothing to fix", r)
	}
}

func TestFixRefusesAPortThatIsNoPort(t *testing.T) {
	for _, port := range []uint32{0, 65536, 70000, 65616} {
		m := everythingHere()
		r := fixUser(t, m, []uint32{8088, port}, true, true).run("y\n", "fix")
		if r.code != 1 || !strings.Contains(r.stderr, fmt.Sprintf("the port %d, which is not from 1 to 65535", port)) || len(m.ran) != 0 {
			t.Errorf("port %d: %v, ran %q; want an error naming it, nothing run", port, r, m.ran)
		}
	}
}

func TestFixGoesOnWhenTheDaemonDoesNotAnswer(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian13}, programs: []string{"newuidmap"}}
	u := userOn(t, shortDir(t)) // no daemon
	m.setUp(u, true, true)
	r := u.run("y\n", "fix")
	wantIn(t, "the output", r.stdout, "This machine's daemon didn't list its containers' ports (\"unavailable: dial unix ", "\"), so they aren't checked.\n", "apt-get install -y podman")
	if r.code != 0 || strings.Join(m.ran, "|") != strings.Join(installPodman, "|") {
		t.Errorf("homestead fix = %v, ran %q; want the package fix run", r, m.ran)
	}
}

// A daemon's answer that is an error shows as its code alone: its text is not
// for root's terminal.
func TestFixShowsOnlyTheCodeOfTheDaemonsError(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian13}, programs: []string{"newuidmap"}}
	u := userOn(t, stubDaemon(t, stubLocal{portsErr: connect.NewError(connect.CodeInternal, "\x1b]0;owned\x07 text")}))
	m.setUp(u, true, true)
	r := u.run("y\n", "fix")
	wantIn(t, "the output", r.stdout, "This machine's daemon didn't list its containers' ports (internal), so they aren't checked.\n")
	if strings.Contains(r.stdout, "owned") || r.code != 0 {
		t.Errorf("homestead fix = %v; want the code alone, and the package fix run", r)
	}
}

func TestFixStopsAtTheFirstFailure(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian13}, failing: "apt-get update"}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	if r.code != 1 || len(m.ran) != 1 || !strings.Contains(r.stderr, "apt-get update failed: exit status 100") {
		t.Errorf("homestead fix = %v, ran %q; want exit 1 naming the first command, the rest not run", r, m.ran)
	}
}

func TestFixOffersUidmapToo(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian13}, programs: []string{"podman"}}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	if r.code != 0 || strings.Join(m.ran, "|") != strings.Join(installUidmap, "|") {
		t.Errorf("homestead fix = %v, ran %q; want uidmap installed", r, m.ran)
	}
	wantIn(t, "the output", r.stdout, "User namespaces: newuidmap is not installed")
}

// A missing package that rootfix has no command for is shown, with no
// command, and nothing is asked or run for it; the fixes that have commands
// still are.
func TestFixSaysWhenItHasNoCommand(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian12}, programs: []string{"newuidmap"}}
	r := fixUser(t, m, nil, true, true).run("y\n", "fix")
	want := "Podman: podman is not installed\n  no command for this system: install it yourself\n"
	if r.code != 1 || r.stdout != want || len(m.ran) != 0 || r.stderr != "" {
		t.Errorf("homestead fix = %v, ran %q; want exit 1 printing %q, nothing asked or run", r, m.ran, want)
	}
}

func TestFixRunsTheOthersWhenOneHasNoCommand(t *testing.T) {
	m := &machine{files: map[string]string{osRelease: debian12, portStart: "1024\n"}, programs: []string{"newuidmap"}}
	r := fixUser(t, m, []uint32{80}, true, true).run("y\n", "fix")
	if r.code != 0 || strings.Join(m.ran, "|") != strings.Join(lowerPort80, "|") {
		t.Errorf("homestead fix = %v, ran %q; want the port fix run, and Podman's shown with no command", r, m.ran)
	}
	wantIn(t, "the output", r.stdout, "Podman: podman is not installed\n  no command for this system: install it yourself\n", "Run these? [y/N] ")
}
