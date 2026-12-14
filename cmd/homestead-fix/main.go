// Command homestead-fix does root's jobs on a node for its daemon, which
// runs it: what `sudo homestead fix --yes` does, by the same code (package
// cli), with no prompt. homestead install puts it in /usr/local/bin, owned
// by root, in the daemon account's group, mode 4750: it runs as root, and
// only root and that account can start it. Before anything else it makes
// itself full root, in a fixed environment, or refuses (start.go). It takes
// no argument, and fixes the node of the default data directory, through
// its socket.
//
// It exits 0 when everything was fixed, or there was nothing to fix; any
// other result exits non-zero, with its reason on the last line of its
// output.
package main

import (
	"fmt"
	"net"
	"os"

	"github.com/szatmary/homestead/internal/cli"
)

func main() {
	if err := start(os.Args[1:], system{}); err != nil {
		fmt.Fprintf(os.Stderr, "homestead-fix: %v\n", err)
		os.Exit(1)
	}
	// The daemon's socket is a path, which a plain net.Dialer dials.
	os.Exit(cli.Run([]string{"fix", "--yes"}, os.Stdin, os.Stdout, os.Stderr, cli.ProcessEnv(&net.Dialer{})))
}
