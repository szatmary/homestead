// Package doctor holds the Doctor's checks: whether a node has the software
// it needs to run containers, with what was found and, for a failure, a
// one-line fix (spec §6.5, §6.13). The engine runs the checks
// (workload.Engine); the reconciler and the page read them.
package doctor

import (
	"slices"
	"strings"
)

// The two commands a fix may be, which a person types at the node, and the
// page offers to copy. Any other fix is text, not a command.
const (
	FixCommand     = "sudo homestead fix"
	InstallCommand = "sudo homestead install"
)

// ShareFoldersCheck is the name of the check of the folders of the shares
// on a node, whose fix is FixCommand: each node runs it itself, and homestead
// fix's lines for it start with it.
const ShareFoldersCheck = "Network folders"

// PodmanCheck is the name of the check of the node's Podman, on Linux and on
// a Mac. A leader-eligible node runs the services container with it, so a
// node whose check fails is a worker only (Podman).
const PodmanCheck = "Podman"

// ServicesCheck is the name of the check of the services container, which a
// node that holds a store runs.
const ServicesCheck = "Services"

// FullDiskAccess is the fix of a network folder that macOS keeps from
// Homestead, which no command gives: a person grants it in the Mac's
// settings.
const FullDiskAccess = "System Settings › Privacy & Security › Full Disk Access: add homestead"

// Check is the result of one of the Doctor's checks on a node.
type Check struct {
	Name  string // what was checked: PodmanCheck, "systemd", "Linux"
	OK    bool   // whether it passed
	Found string // what was found: "5.4.2", "not installed"
	Fix   string // for a failure, a one-line fix: FixCommand, InstallCommand, or text; for a note, what the note says, or its fix; empty when OK
	Note  bool   // information, never a problem: a node that is not Linux, or a worker's missing Podman, which only the services need
	// Containers names the containers a failure affects, when it affects
	// only those: the node runs the rest.
	Containers []string
	// Contained says a failure affects only the containers it names, even
	// when it names none, as the Network folders check's, whose containers
	// wait on their shares: the node runs the rest.
	Contained bool
}

// Equal reports whether c and d are the same result.
func (c Check) Equal(d Check) bool {
	return c.Name == d.Name && c.OK == d.OK && c.Found == d.Found && c.Fix == d.Fix && c.Note == d.Note &&
		slices.Equal(c.Containers, d.Containers) && c.Contained == d.Contained
}

// CommandLine returns args as one line a POSIX shell reads back as args:
// a word with anything but letters, digits and -_./=:@+, is single-quoted.
// So is a first word that holds =, which the shell would read as an
// assignment.
func CommandLine(args []string) string {
	words := make([]string, len(args))
	for i, a := range args {
		if a == "" || strings.ContainsFunc(a, special) || (i == 0 && strings.Contains(a, "=")) {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		words[i] = a
	}
	return strings.Join(words, " ")
}

// special reports whether r is anything but an ASCII letter or digit, or
// one of -_./=:@+, which a POSIX shell reads as themselves.
func special(r rune) bool {
	switch {
	case 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z', '0' <= r && r <= '9':
		return false
	}
	return !strings.ContainsRune("-_./=:@+", r)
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

// Blocking returns the first check that failed, notes included, and names no
// containers, unless it is contained: the reason the node cannot run
// containers (spec §6.4, step 2). A failure that names containers holds
// those back alone. ok is false if no check blocks.
func Blocking(checks []Check) (c Check, ok bool) {
	for _, c := range checks {
		if !c.OK && len(c.Containers) == 0 && !c.Contained {
			return c, true
		}
	}
	return Check{}, false
}

// Podman returns the PodmanCheck among checks, a node's, and whether they
// hold one: a node on an OS Homestead runs no Podman on holds none. A node
// may be leader-eligible only if the check is there and passed.
func Podman(checks []Check) (c Check, ok bool) {
	i := slices.IndexFunc(checks, func(c Check) bool { return c.Name == PodmanCheck })
	if i < 0 {
		return Check{}, false
	}
	return checks[i], true
}
