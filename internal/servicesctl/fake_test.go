package servicesctl

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/szatmary/homestead/internal/podmancmd"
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
	// answers holds answers that the fake gives in place of its own, to each
	// call whose arguments, joined by spaces, start with the key: they need
	// not overlap.
	answers map[string]fakeAnswer
}

// fakeAnswer is what podman writes, and the status it exits with: a call
// fails unless it is 0. One that hangs, as a podman stuck on a lock or on a
// Mac's machine whose API doesn't answer, writes nothing until its context
// ends, which kills it, or hangFor passes.
type fakeAnswer struct {
	out   string
	code  int
	hangs bool
}

// hangFor is how long a call whose answer hangs takes, unless its context
// ends first.
const hangFor = time.Hour

// exitStatus is the error of a podman that exited with a status other than
// 0, as an *exec.ExitError of podmancmd.New's is.
type exitStatus int

func (e exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func (e exitStatus) ExitCode() int { return int(e) }

// errExit is podman's status for a command that failed.
const errExit = exitStatus(125)

type fakeContainer struct {
	status      string // as `podman container inspect` gives .State.Status
	image       string // as it gives .ImageName
	credentials string // its label homestead.credentials
	port        string // its label homestead.port
}

func newFakePodman() *fakePodman {
	return &fakePodman{images: map[string]bool{}, machine: "running", answers: map[string]fakeAnswer{}}
}

func (f *fakePodman) Run(ctx context.Context, c podmancmd.Command) error {
	out, err := f.answer(ctx, c.Env, c.Stdin, c.Args...)
	c.Stdout.Write(out)
	return err
}

// answer records the call, and returns what podman writes, and how it exits.
func (f *fakePodman) answer(ctx context.Context, env []string, stdin io.Reader, args ...string) ([]byte, error) {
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
	for prefix, a := range f.answers {
		if strings.HasPrefix(line, prefix) {
			if a.hangs {
				f.mu.Unlock()
				defer f.mu.Lock()
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(hangFor):
					return nil, nil
				}
			}
			if a.code != 0 {
				return []byte(a.out), exitStatus(a.code)
			}
			return []byte(a.out), nil
		}
	}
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
		f.machine = "running"
		return nil, nil
	case line == "machine stop homestead":
		f.machine = "stopped"
		return nil, nil
	case len(args) == 3 && args[0] == "image" && args[1] == "exists":
		if f.images[args[2]] {
			return nil, nil
		}
		return nil, exitStatus(1)
	case line == "image ls --noheading --format {{.Repository}}:{{.Tag}} --filter reference=localhost/homestead-services":
		var out strings.Builder
		for _, image := range slices.Sorted(maps.Keys(f.images)) {
			if strings.HasPrefix(image, "localhost/homestead-services:") {
				out.WriteString(image + "\n")
			}
		}
		return []byte(out.String()), nil
	case len(args) > 2 && args[0] == "image" && args[1] == "rm":
		for _, image := range args[2:] {
			if !f.images[image] {
				return []byte("Error: " + image + ": image not known\n"), exitStatus(1)
			}
		}
		for _, image := range args[2:] {
			delete(f.images, image)
		}
		return nil, nil
	case args[0] == "import":
		f.images[args[len(args)-1]] = true
		return []byte("sha256:0123\n"), nil
	case line == "container inspect --format {{.State.Status}} {{.ImageName}} credentials={{index .Config.Labels \"homestead.credentials\"}} port={{index .Config.Labels \"homestead.port\"}} homestead-services":
		if f.container == nil {
			return []byte("Error: no such container homestead-services\n"), errExit
		}
		return []byte(f.container.status + " " + f.container.image + " credentials=" + f.container.credentials + " port=" + f.container.port + "\n"), nil
	case line == "stop --time=120 homestead-services":
		f.container.status = "exited"
		return nil, nil
	case line == "logs --tail 20 homestead-services" && f.container != nil:
		return []byte("the services stopped\n"), nil
	case line == "rm --force --time=120 --ignore homestead-services", line == "rm --force --time=0 --ignore homestead-services":
		f.container = nil
		return nil, nil
	case args[0] == "run":
		if f.container != nil {
			return []byte("Error: the container name \"homestead-services\" is already in use\n"), errExit
		}
		labels := map[string]string{}
		for i, arg := range args {
			if arg == "--label" {
				name, value, _ := strings.Cut(args[i+1], "=")
				labels[name] = value
			}
		}
		f.container = &fakeContainer{status: "running", image: args[slices.Index(args, "services")-1], credentials: labels["homestead.credentials"], port: labels["homestead.port"]}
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
