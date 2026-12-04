// Command homestead is the Homestead cluster node and its command-line tool
// (spec §5). The node's own commands are here: `homestead daemon` runs the
// node, and `homestead install` and `homestead uninstall` make it this
// machine's system service, and stop it being one. Every other command line
// is the tool's, which package cli runs.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"golang.org/x/term"

	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/cli"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/logfile"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/service"
	"github.com/szatmary/homestead/internal/transport"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// run runs the command that args name, and returns the exit status: 0 for
// success, 1 for a command that failed, and 2 for a command line that the
// command does not take. A command line that names none of the node's own
// commands is the tool's, whose exit status cli.Run returns.
func run(args []string) int {
	commands := map[string]func([]string) error{
		"daemon":    runDaemon,
		"install":   install,
		"uninstall": uninstall,
	}
	var command func([]string) error
	if len(args) > 0 {
		command = commands[args[0]]
	}
	if command == nil {
		return cli.Run(args, os.Stdin, os.Stdout, os.Stderr, toolEnv())
	}
	err := command(args[1:])
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.As(err, new(usageError)):
		fmt.Fprintf(os.Stderr, "homestead: %v\n%s", err, cli.Usage)
		return 2
	case err != nil:
		fmt.Fprintf(os.Stderr, "homestead: %v\n", err)
		return 1
	}
	return 0
}

// toolEnv is the command-line tool's Env, from this process: the system's
// data directory, the user's config directory, or none when the system names
// none for the user (cli.Env), and whether standard input is a terminal.
func toolEnv() cli.Env {
	configDir, err := os.UserConfigDir()
	if err != nil {
		configDir = "" // a command that needs it says so (cli.Env)
	}
	return cli.Env{
		DataDir:    nodefiles.DefaultDir(),
		ConfigDir:  configDir,
		Dialer:     &net.Dialer{},
		IsTerminal: term.IsTerminal(int(os.Stdin.Fd())),
	}
}

// usageError is a command line that the command does not take.
type usageError struct{ error }

// parse parses args, the arguments of command, into the flags that define
// sets, and refuses any argument besides them.
func parse(command string, args []string, define func(*flag.FlagSet)) error {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	define(flags)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stdout, cli.Usage)
			return err
		}
		return usageError{err}
	}
	if flags.NArg() > 0 {
		return usageError{fmt.Errorf("%s takes no argument %q", command, flags.Arg(0))}
	}
	return nil
}

// dataDirFlag defines --data-dir on flags, into dir, defaulting to this
// system's data directory (spec §6).
func dataDirFlag(flags *flag.FlagSet, dir *string) {
	flags.StringVar(dir, "data-dir", nodefiles.DefaultDir(), "the node's data directory")
}

// runDaemon is `homestead daemon`: it runs this machine's node until it is
// interrupted or terminated.
func runDaemon(args []string) (err error) {
	var dataDir, listen, logFile string
	if err := parse("daemon", args, func(flags *flag.FlagSet) {
		dataDirFlag(flags, &dataDir)
		flags.StringVar(&listen, "listen", fmt.Sprintf(":%d", transport.DefaultPort), "the address of the node's one port")
		flags.StringVar(&logFile, "log-file", "", "the file to log to in place of stderr, which the daemon rotates by size")
	}); err != nil {
		return err
	}
	if dataDir, err = filepath.Abs(dataDir); err != nil {
		return err
	}
	var logTo io.Writer = os.Stderr
	if logFile != "" {
		// A rotation that fails once the log is open is reported on
		// stderr, which launchd writes to the crash log.
		f, openErr := logfile.Open(logFile, logfile.Limit, os.Stderr)
		if openErr != nil {
			return openErr
		}
		defer func() { err = errors.Join(err, f.Close()) }()
		logTo = f
	}
	log := slog.New(slog.NewTextHandler(logTo, nil))
	host, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("read the machine's hostname: %w", err)
	}
	hostname, err := ca.HostnameLabel(host)
	if err != nil {
		return err
	}
	facts, err := nodeinfo.ReadFacts(log)
	if err != nil {
		return err
	}
	d, err := daemon.New(daemon.Config{
		DataDir:    dataDir,
		ListenAddr: listen,
		Hostname:   hostname,
		Facts:      facts,
		Clock:      clock.Real(),
		Dialer:     &net.Dialer{},
		Listen:     func(addr string) (net.Listener, error) { return net.Listen("tcp", addr) },
		GPU:        nodeinfo.DetectGPU(),
		Log:        log,
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return d.Run(ctx)
}

// install is `homestead install`: it makes this binary's daemon the system
// service, with the data directory that --data-dir names.
func install(args []string) error {
	var dataDir string
	if err := parse("install", args, func(flags *flag.FlagSet) { dataDirFlag(flags, &dataDir) }); err != nil {
		return err
	}
	dataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	binary, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find this binary: %w", err)
	}
	if binary, err = filepath.EvalSymlinks(binary); err != nil {
		return fmt.Errorf("find this binary: %w", err)
	}
	return service.Install(binary, dataDir)
}

// uninstall is `homestead uninstall`: it removes the system service, and
// leaves the data directory.
func uninstall(args []string) error {
	if err := parse("uninstall", args, func(*flag.FlagSet) {}); err != nil {
		return err
	}
	return service.Uninstall()
}
