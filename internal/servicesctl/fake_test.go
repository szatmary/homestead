package servicesctl

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
)

// podmanCall is one call a fakePodman was given.
type podmanCall struct {
	args  []string
	env   []string
	stdin []byte // all of it, read as the call ran; nil if it had none
}

// fakePodman is a Podman that these tests drive: it has the images, the
// container, the volume and, on a Mac, the machine it is set up with, and
// changes them as the calls it is given would; it records every call.
type fakePodman struct {
	mu        sync.Mutex
	calls     []podmanCall
	images    map[string]bool
	container *fakeContainer // nil while there is none
	volume    bool
	// machine is the state of the Mac's machine: "running", "stopped", or ""
	// while there is none. It starts "running".
	machine string
	// startFails is what a failing `machine start` writes; empty while it
	// works.
	startFails string
}

type fakeContainer struct {
	status string // as `podman container inspect` gives .State.Status
	image  string // as it gives .ImageName
}

func newFakePodman() *fakePodman {
	return &fakePodman{images: map[string]bool{}, machine: "running"}
}

var errExit = errors.New("exit status 125")

func (f *fakePodman) Podman(_ context.Context, env []string, stdin io.Reader, args ...string) ([]byte, error) {
	call := podmanCall{args: slices.Clone(args), env: slices.Clone(env)}
	if stdin != nil {
		data, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		call.stdin = data
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	line := strings.Join(args, " ")
	switch {
	case line == "machine inspect homestead --format {{.State}}":
		if f.machine == "" {
			return []byte("Error: homestead: VM does not exist\n"), errExit
		}
		return []byte(f.machine + "\n"), nil
	case strings.HasPrefix(line, "machine init "):
		f.machine = "stopped"
		return nil, nil
	case line == "machine start homestead":
		if f.startFails != "" {
			return []byte("Starting machine \"homestead\"\n" + f.startFails + "\n"), errExit
		}
		f.machine = "running"
		return nil, nil
	case len(args) == 3 && args[0] == "image" && args[1] == "exists":
		if f.images[args[2]] {
			return nil, nil
		}
		return nil, errors.New("exit status 1")
	case args[0] == "import":
		f.images[args[len(args)-1]] = true
		return []byte("sha256:0123\n"), nil
	case line == "container inspect --format {{.State.Status}} {{.ImageName}} homestead-services":
		if f.container == nil {
			return []byte("Error: no such container homestead-services\n"), errExit
		}
		return []byte(f.container.status + " " + f.container.image + "\n"), nil
	case line == "rm --force --ignore homestead-services":
		f.container = nil
		return nil, nil
	case args[0] == "run":
		if f.container != nil {
			return []byte("Error: the container name \"homestead-services\" is already in use\n"), errExit
		}
		f.container = &fakeContainer{status: "running", image: args[slices.Index(args, "services")-1]}
		f.volume = true
		return []byte("0123abcd\n"), nil
	case line == "start homestead-services":
		f.container.status = "running"
		return nil, nil
	case line == "volume ls --quiet":
		if f.volume {
			return []byte("other\nhomestead-services\n"), nil
		}
		return []byte("other\n"), nil
	case line == "volume rm homestead-services":
		f.volume = false
		return nil, nil
	}
	return []byte("Error: the fake has no answer for podman " + line + "\n"), errExit
}

// take returns the calls since the last take.
func (f *fakePodman) take() []podmanCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls
	f.calls = nil
	return calls
}

// lines returns the arguments of each of calls, joined by spaces.
func lines(calls []podmanCall) []string {
	out := make([]string, len(calls))
	for i, c := range calls {
		out[i] = strings.Join(c.args, " ")
	}
	return out
}

// named returns the calls of calls whose first argument is first.
func named(calls []podmanCall, first string) []podmanCall {
	var out []podmanCall
	for _, c := range calls {
		if len(c.args) > 0 && c.args[0] == first {
			out = append(out, c)
		}
	}
	return out
}
