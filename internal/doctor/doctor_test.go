package doctor

import "testing"

var (
	podmanOK      = Check{Name: "Podman", OK: true, Found: "5.4.2"}
	podmanMissing = Check{Name: "Podman", Found: "not installed", Fix: "sudo apt install podman"}
	systemdOK     = Check{Name: "systemd", OK: true, Found: "257"}
	systemdDown   = Check{Name: "systemd", Found: "no answer on the system bus", Fix: "containers need systemd as the init system, reachable on the system D-Bus"}
	notLinux      = Check{Name: "Linux", Found: "darwin", Fix: "containers run on Linux nodes only, for now", Note: true}
)

func TestProblemsIgnoresNotes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		checks []Check
		want   int
	}{
		{"none", nil, 0},
		{"all pass", []Check{podmanOK, systemdOK}, 0},
		{"one fails", []Check{podmanMissing, systemdOK}, 1},
		{"both fail", []Check{podmanMissing, systemdDown}, 2},
		{"a note", []Check{notLinux}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Problems(tc.checks); got != tc.want {
				t.Errorf("Problems(%v) = %d, want %d", tc.checks, got, tc.want)
			}
		})
	}
}

func TestBlockingIncludesNotes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		checks []Check
		want   Check
		ok     bool
	}{
		{"none", nil, Check{}, false},
		{"all pass", []Check{podmanOK, systemdOK}, Check{}, false},
		{"the first that fails", []Check{podmanOK, systemdDown, podmanMissing}, systemdDown, true},
		{"a note", []Check{notLinux}, notLinux, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Blocking(tc.checks)
			if !got.Equal(tc.want) || ok != tc.ok {
				t.Errorf("Blocking(%v) = %v, %t, want %v, %t", tc.checks, got, ok, tc.want, tc.ok)
			}
		})
	}
}

// Equal compares every field, the commands of Run included; no Run and an
// empty one are the same.
func TestCheckEqual(t *testing.T) {
	withRun := podmanMissing
	withRun.Run = [][]string{{"apt-get", "update"}, {"apt-get", "install", "-y", "podman"}}
	for _, tc := range []struct {
		name string
		a, b Check
		want bool
	}{
		{"the same", withRun, withRun, true},
		{"no Run and an empty one", podmanMissing, Check{Name: "Podman", Found: "not installed", Fix: "sudo apt install podman", Run: [][]string{}}, true},
		{"another field", podmanOK, podmanMissing, false},
		{"a Run and none", withRun, podmanMissing, false},
		{"another command", withRun, Check{Name: "Podman", Found: "not installed", Fix: "sudo apt install podman", Run: [][]string{{"apt-get", "update"}, {"apt-get", "install", "podman"}}}, false},
		{"one command fewer", withRun, Check{Name: "Podman", Found: "not installed", Fix: "sudo apt install podman", Run: [][]string{{"apt-get", "update"}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.a.Equal(tc.b); got != tc.want {
				t.Errorf("%v.Equal(%v) = %t, want %t", tc.a, tc.b, got, tc.want)
			}
			if got := tc.b.Equal(tc.a); got != tc.want {
				t.Errorf("%v.Equal(%v) = %t, want %t", tc.b, tc.a, got, tc.want)
			}
		})
	}
}

func TestCommandLine(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"apt-get", "install", "-y", "podman"}, "apt-get install -y podman"},
		{[]string{"env", "DEBIAN_FRONTEND=noninteractive", "apt-get", "install", "-y", "podman"}, "env DEBIAN_FRONTEND=noninteractive apt-get install -y podman"},
		{[]string{"sh", "-c", "a b"}, "sh -c 'a b'"},
		{[]string{"echo", "it's"}, `echo 'it'\''s'`},
		{[]string{"sudo", "-p", "", "--", "true"}, "sudo -p '' -- true"},
		{[]string{"/usr/bin/x", "a_b.c:d@e+f"}, "/usr/bin/x a_b.c:d@e+f"},
		{[]string{"echo", "$HOME", "*", "a,b", "~", "é"}, `echo '$HOME' '*' 'a,b' '~' 'é'`},
		// A first word with = would be read as an assignment, not a command.
		{[]string{"a=b", "c=d"}, "'a=b' c=d"},
	} {
		if got := CommandLine(tc.args); got != tc.want {
			t.Errorf("CommandLine(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}
