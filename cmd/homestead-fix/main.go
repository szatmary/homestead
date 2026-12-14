// Command homestead-fix does root's jobs on a node for its daemon, which
// runs it: what `sudo homestead fix --yes` does, by the same code (package
// cli), with no prompt. homestead install puts it at service.HelperPath,
// in a folder only root may change, owned by root, in the daemon account's
// group, mode 4750: it runs as root, and only root and that account can
// start it. Before anything else it makes itself full root, with nothing
// of its caller's process, in a fixed environment, or refuses (start.go,
// inherited.go). It takes no argument, and fixes the node of the default
// data directory, through its socket.
//
// It exits 0 when everything was fixed, or there was nothing to fix; any
// other result exits 1, with its reason on the last line of its output,
// on stderr. A fix that runs past limit, 10 minutes, it ends itself,
// killing the command it runs (limit.go).
package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"strings"

	"github.com/szatmary/homestead/internal/cli"
)

func main() {
	dropCallerSignals()
	if err := start(os.Args[1:], system{}); err != nil {
		fmt.Fprintf(os.Stderr, "homestead-fix: %v\n", err)
		os.Exit(1)
	}
	// The daemon's socket is a path, which a plain net.Dialer dials.
	env := cli.ProcessEnv(&net.Dialer{})
	r := &runner{}
	env.Run = r.command
	err := r.within(func() error {
		return cli.Command([]string{"fix", "--yes"}, os.Stdin, r.writer(os.Stdout), env)
	})
	os.Exit(r.finish(err, os.Stderr))
}

// finish returns the exit status of a fix whose error is err: 0 for none;
// otherwise 1, once it has printed what failed on stderr, on one line,
// which is the last the helper prints. The fix has printed what failed
// already, as it went, but other lines may have followed it.
func finish(err error, stderr io.Writer) int {
	if err == nil {
		return 0
	}
	fmt.Fprintf(stderr, "homestead-fix: %s\n", strings.ReplaceAll(err.Error(), "\n", "; "))
	return 1
}
