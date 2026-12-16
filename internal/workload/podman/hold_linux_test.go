package podman

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The commands ensureHold runs, as fakePodman shows them.
const (
	inspectHold = `podman container inspect --format {{index .Config.Labels "homestead.hold"}} homestead-devices-hold`
	removeHold  = "podman rm --force --ignore homestead-devices-hold"
	holdImage   = "podman image exists localhost/homestead-hold"
	createHold  = "podman create --name homestead-devices-hold --label homestead.hold=4194305 --userns=auto:gidmapping=1023:4194305:1 localhost/homestead-hold /hold"
)

// fakePodman is the engine's run for Podman's commands: it records each,
// its arguments joined by spaces, and the standard input of each given one,
// by the command so shown, and answers it from answers; a command with no
// answer prints nothing and succeeds.
type fakePodman struct {
	ran     []string
	inputs  map[string]string
	answers map[string]answer
}

type answer struct {
	out string
	err error
}

func (f *fakePodman) run(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	command := strings.Join(append([]string{name}, args...), " ")
	f.ran = append(f.ran, command)
	if stdin != nil {
		if f.inputs == nil {
			f.inputs = map[string]string{}
		}
		f.inputs[command] = string(stdin)
	}
	a := f.answers[command]
	return []byte(a.out), a.err
}

// noHold is Podman's answer to the inspect of a placeholder that isn't there.
var noHold = answer{"Error: no such container homestead-devices-hold\n", errors.New("exit status 125")}

// With no placeholder and no image, the image is imported from an empty
// archive, which is then removed, and the placeholder is made from it.
func TestHoldMadeWhenMissing(t *testing.T) {
	e := testEngine(t, t.TempDir(), nil)
	f := &fakePodman{answers: map[string]answer{
		inspectHold: noHold,
		holdImage:   {"", errors.New("exit status 1")},
	}}
	var archive string
	var imported []byte
	e.run = func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
		if args[0] == "import" {
			archive = args[1]
			var err error
			if imported, err = os.ReadFile(archive); err != nil {
				t.Errorf("read the archive to import: %v", err)
			}
		}
		return f.run(ctx, stdin, name, args...)
	}
	if err := e.ensureHold(t.Context(), 4194305); err != nil {
		t.Fatal(err)
	}
	want := []string{inspectHold, removeHold, holdImage, "podman import " + archive + " localhost/homestead-hold", createHold}
	if !slices.Equal(f.ran, want) {
		t.Errorf("ran\n%s\nwant\n%s", strings.Join(f.ran, "\n"), strings.Join(want, "\n"))
	}
	if dir, base := filepath.Split(archive); dir != e.dataDir+"/" || !strings.HasPrefix(base, "hold-") || !strings.HasSuffix(base, ".tar") {
		t.Errorf("the archive was %s, want %s/hold-*.tar", archive, e.dataDir)
	}
	if !bytes.Equal(imported, make([]byte, 1024)) {
		t.Errorf("the archive held %d bytes, %q; want 1,024 zero bytes", len(imported), imported)
	}
	if _, err := os.Stat(archive); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the archive after the import: %v, want it removed", err)
	}
}

// A placeholder that holds the ID already is left alone, whatever Podman
// warns of first.
func TestHoldKeptWhenLabelMatches(t *testing.T) {
	e := testEngine(t, t.TempDir(), nil)
	f := &fakePodman{answers: map[string]answer{inspectHold: {"WARN[0000] \"/\" is not a shared mount\n4194305\n", nil}}}
	e.run = f.run
	if err := e.ensureHold(t.Context(), 4194305); err != nil {
		t.Fatal(err)
	}
	if want := []string{inspectHold}; !slices.Equal(f.ran, want) {
		t.Errorf("ran %q, want %q", f.ran, want)
	}
}

// A placeholder for another ID, as after the account's sub-IDs changed, is
// replaced from the image there is.
func TestHoldReplacedWhenLabelDiffers(t *testing.T) {
	e := testEngine(t, t.TempDir(), nil)
	f := &fakePodman{answers: map[string]answer{inspectHold: {"4194300\n", nil}}}
	e.run = f.run
	if err := e.ensureHold(t.Context(), 4194305); err != nil {
		t.Fatal(err)
	}
	if want := []string{inspectHold, removeHold, holdImage, createHold}; !slices.Equal(f.ran, want) {
		t.Errorf("ran\n%s\nwant\n%s", strings.Join(f.ran, "\n"), strings.Join(want, "\n"))
	}
}

// A placeholder that can't be made fails the User namespaces check, which
// blocks the node, with the last line Podman wrote.
func TestHoldFailureFailsCheck(t *testing.T) {
	e := accountEngine(t)
	writeRoot(t, e.root, "/etc/group", "root:x:0:\nhomestead-devices:x:990:\n")
	f := &fakePodman{answers: map[string]answer{
		"podman unshare cat /proc/self/gid_map": {gidMap, nil},
		inspectHold:                             noHold,
		createHold:                              {"WARN[0000] a warning\nError: creating container storage: not enough unused IDs in user namespace\n", errors.New("exit status 125")},
	}}
	e.run = f.run
	c := e.userNamespacesCheck(t.Context())
	if c.OK || c.Found != "can't keep homestead-devices-hold: Error: creating container storage: not enough unused IDs in user namespace" || c.Fix != "check the account's Podman" {
		t.Errorf("userNamespacesCheck = %+v, want it failed, naming Podman's error, with the fix \"check the account's Podman\"", c)
	}
}
