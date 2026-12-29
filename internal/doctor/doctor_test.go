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

// A failed check that names containers blocks those containers, not the
// node: Blocking passes it by.
func TestBlockingSkipsAContainersCheck(t *testing.T) {
	lowPorts := Check{Name: "Low ports", Found: "ports below 1024: web 80", Fix: "sudo homestead fix", Containers: []string{"web"}}
	if got, ok := Blocking([]Check{podmanOK, lowPorts}); ok {
		t.Errorf("Blocking = %v, true, want none", got)
	}
	if got, ok := Blocking([]Check{lowPorts, systemdDown}); !ok || !got.Equal(systemdDown) {
		t.Errorf("Blocking = %v, %t, want %v, true", got, ok, systemdDown)
	}
	// A failure that names no containers blocks the node, however it holds
	// none.
	none := systemdDown
	none.Containers = []string{}
	if got, ok := Blocking([]Check{podmanOK, none}); !ok || !got.Equal(none) {
		t.Errorf("Blocking = %v, %t, want %v, true", got, ok, none)
	}
	if n := Problems([]Check{lowPorts}); n != 1 {
		t.Errorf("Problems = %d, want 1: the check is a problem on the page", n)
	}
}

// A contained failure that names no containers blocks nothing: it holds
// back no container, and the node runs the rest. It is a problem all the
// same.
func TestBlockingSkipsAContainedCheck(t *testing.T) {
	folders := Check{Name: "Network folders", Found: "Homestead can't write /srv/media", Fix: FixCommand, Contained: true}
	if got, ok := Blocking([]Check{podmanOK, folders}); ok {
		t.Errorf("Blocking = %v, true, want none", got)
	}
	if n := Problems([]Check{folders}); n != 1 {
		t.Errorf("Problems = %d, want 1: the check is a problem on the page", n)
	}
	if folders.Equal(Check{Name: folders.Name, Found: folders.Found, Fix: folders.Fix}) {
		t.Error("a contained check equals one that isn't")
	}
}

// Podman finds the Podman check among a node's, wherever it is, and says
// when there is none.
func TestPodmanFindsTheCheck(t *testing.T) {
	if c, ok := Podman([]Check{systemdOK, podmanMissing}); !ok || !c.Equal(podmanMissing) {
		t.Errorf("Podman = %+v, %v; want %+v, true", c, ok, podmanMissing)
	}
	if c, ok := Podman([]Check{notLinux}); ok || c.OK {
		t.Errorf("Podman of a node with no Podman check = %+v, %v; want none, false", c, ok)
	}
}

func TestCheckEqual(t *testing.T) {
	for _, tc := range []struct {
		name string
		a, b Check
		want bool
	}{
		{"the same", podmanMissing, podmanMissing, true},
		{"another field", podmanOK, podmanMissing, false},
		{"the same containers", Check{Name: "L", Containers: []string{"a"}}, Check{Name: "L", Containers: []string{"a"}}, true},
		{"other containers", Check{Name: "L", Containers: []string{"a"}}, Check{Name: "L", Containers: []string{"b"}}, false},
		{"another fix", podmanMissing, Check{Name: "Podman", Found: "not installed", Fix: "sudo homestead fix"}, false},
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
