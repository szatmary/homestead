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
			if got != tc.want || ok != tc.ok {
				t.Errorf("Blocking(%v) = %v, %t, want %v, %t", tc.checks, got, ok, tc.want, tc.ok)
			}
		})
	}
}
