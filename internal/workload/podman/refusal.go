package podman

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/szatmary/homestead/internal/workload"
)

// The parts of the generator's lines that are no part of the reason (spec
// §6.12).
var (
	// generatorPrefix begins a line when the generator logs through the
	// journal.
	generatorPrefix = regexp.MustCompile(`^quadlet-generator\[\d+\]: `)
	// convertingPrefix begins the line of a file the generator could not
	// convert.
	convertingPrefix = regexp.MustCompile(`^converting "[^"]*": `)
	// usersPathPrefix begins the line that Podman 4.9.3's user generator
	// prints for the per-user directory under /etc/containers/systemd/users,
	// which it looks for and need not find: not about any file.
	usersPathPrefix = `Error occurred resolving path "/etc/containers/systemd/users/`
	// loadingPrefix begins the line of a file the generator could not read.
	loadingPrefix = regexp.MustCompile(`^error loading "[^"]*", `)
)

// dryRun runs the generator at path with args, which are --dryrun and, in the
// user scope, --user: it reads every quadlet file of the scope as systemd's
// run did, and returns its standard error: a
// line for each file it could not use (spec §6.12). The generator exits 0,
// or 1 when any file has a problem, which is expected. It is an error when
// the generator cannot be run, exits with any other code, which the error
// names, or takes longer than timeout, a whole number of seconds, which
// kills it.
func dryRun(ctx context.Context, path string, args []string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("took longer than %d seconds", timeout/time.Second))
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx) // the bound or the caller ended it, and killed it
		} else if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
			err = nil // the generator found problems, which its standard error names
		}
		if err != nil {
			return "", fmt.Errorf("run %s %s: %w", path, strings.Join(args, " "), err)
		}
	}
	return stderr.String(), nil
}

// refusal picks the reason for the file named name, at path, out of the
// standard error of the generator's dry run, and gives it the detail of its
// case, by the rules of §6.12.
func refusal(stderr, name, path string) workload.Refusal {
	var named, others []string
	for line := range strings.SplitSeq(stderr, "\n") {
		line = generatorPrefix.ReplaceAllString(strings.TrimSpace(line), "")
		switch {
		case line == "":
		case strings.Contains(line, `"`+name+`"`) || strings.Contains(line, `"`+path+`"`):
			line = convertingPrefix.ReplaceAllString(line, "")
			line = loadingPrefix.ReplaceAllString(line, "")
			line, _ = strings.CutSuffix(line, " in "+path)
			named = append(named, line)
		case !strings.HasPrefix(line, "Loading source unit file") && !strings.HasPrefix(line, "Warning:") && !strings.HasPrefix(line, usersPathPrefix):
			// Not about the file, as far as the line says: its reason only
			// if no line names the file, as when the generator stopped at
			// someone else's file. It is kept whole, since the other file's
			// name is what the user needs to find it.
			others = append(others, line)
		}
	}
	switch {
	case len(named) > 0:
		return workload.Refusal{Detail: "Podman refused the file: " + strings.Join(named, "; ")}
	case len(others) > 0:
		// Not a fault in the container's own file, and it must not read as one.
		return workload.Refusal{
			Detail:    "Podman made no unit from the file, because of a problem elsewhere: " + strings.Join(others, "; "),
			Elsewhere: true,
		}
	}
	return workload.Refusal{Detail: "Podman's quadlet generator made no unit from the file, and its dry run gives no reason"}
}
