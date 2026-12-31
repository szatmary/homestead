// Command homestead-fix does root's jobs on a node for its daemon, which
// runs it: what `sudo homestead fix --yes` does, by the same code (package
// cli), with no prompt. homestead install puts it at service.HelperPath,
// in a folder only root may change, owned by root, in the daemon account's
// group, mode 4750: it runs as root, and only root and that account can
// start it. Before anything else it makes itself full root, with nothing
// of its caller's process, in a fixed environment, or refuses (start.go,
// inherited.go). It takes no argument, and fixes the node of the default
// data directory, through its socket. When the daemon has staged a release
// there (release.StageDir), it installs that instead, if it is signed with a
// key built in and is not older than the one installed
// (rootfix.InstallStaged).
//
// It exits 0 when everything was fixed or installed, or there was nothing to
// do; any other result exits 1, with its reason on the last line of its
// output, on stderr. Work that runs past limit, 10 minutes, it ends itself,
// killing the command it runs (limit.go); the install of a release gets as long
// again, from its start. On Linux, installing a release
// restarts the daemon, which ends the helper too.
package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/szatmary/homestead/internal/cli"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/rootfix"
	"github.com/szatmary/homestead/internal/rootfolder"
	"github.com/szatmary/homestead/internal/service"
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
	out := r.writer(os.Stdout)
	err := r.within(func() error {
		return rootJobs(
			func() (bool, error) { return installStaged(r, out) },
			func() error { return cli.Command([]string{"fix", "--yes"}, os.Stdin, out, env) })
	})
	os.Exit(r.finish(err, os.Stderr))
}

// rootJobs installs the release that the daemon staged, with install, which
// reports whether there is one; with none, it runs fix, the fixes. A staged
// release that can't be installed is an error, and no fix runs.
func rootJobs(install func() (staged bool, err error), fix func() error) error {
	if staged, err := install(); staged || err != nil {
		return err
	}
	return fix()
}

// installStaged is rootfix.InstallStaged on this machine, with the keys built
// into this program, as part of the run r, and what it says on out.
func installStaged(r *runner, out io.Writer) (bool, error) {
	version, err := release.VersionFrom(debug.ReadBuildInfo())
	if err != nil {
		return false, err
	}
	return rootfix.InstallStaged(context.Background(), rootfix.Update{
		DataDir:    nodefiles.DefaultDir(),
		Folder:     rootfolder.Folder{Dir: rootfolder.Path, Owner: 0},
		System:     runtime.GOOS + "-" + runtime.GOARCH,
		Verify:     release.Verify,
		Installing: r.renew,
		Host:       service.Host{Run: r.output, Out: out, Version: version, ProgramVersion: release.ProgramVersion},
	})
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
