// Package doctor holds the Doctor's checks: whether a node has the software
// it needs to run containers, with what was found and, for a failure, a
// one-line fix (spec §6.5). The engine runs the checks (workload.Engine);
// the reconciler and the page read them.
package doctor

// Check is the result of one of the Doctor's checks on a node.
type Check struct {
	Name  string // what was checked: "Podman", "systemd", "Linux"
	OK    bool   // whether it passed
	Found string // what was found: "5.4.2", "not installed"
	Fix   string // for a failure, a one-line fix; for a note, what the note says; empty when OK
	Note  bool   // information the user cannot act on, such as a node that is not Linux; never a problem
}

// Problems counts the checks that failed and are not notes: the node's
// problems, as the Overview counts them.
func Problems(checks []Check) int {
	n := 0
	for _, c := range checks {
		if !c.OK && !c.Note {
			n++
		}
	}
	return n
}

// Blocking returns the first check that failed, notes included: the reason
// the node cannot run containers (spec §6.4, step 2). ok is false if every
// check passed.
func Blocking(checks []Check) (c Check, ok bool) {
	for _, c := range checks {
		if !c.OK {
			return c, true
		}
	}
	return Check{}, false
}
