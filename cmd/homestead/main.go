// Command homestead is the Homestead cluster node (spec §5): `homestead
// daemon` runs the node, and `homestead install` and `homestead uninstall`
// make it this machine's system service, and stop it being one.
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
	"time"

	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/logfile"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/service"
	"github.com/szatmary/homestead/internal/transport"
)

const usage = `usage:
  homestead daemon [--data-dir DIR] [--listen HOST:PORT] [--log-file FILE]
                                       run this machine's node, logging to stderr,
                                       or to FILE, which it rotates at 10 MiB
  homestead install [--data-dir DIR]   run it as the system service (as root)
  homestead uninstall                  stop running it as the system service (as root)
`

func main() {
	os.Exit(run(os.Args[1:]))
}

// run runs the command that args name, and returns the exit status: 2 for a
// command line that names none.
func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	commands := map[string]func([]string) error{
		"daemon":    runDaemon,
		"install":   install,
		"uninstall": uninstall,
	}
	command, ok := commands[args[0]]
	if !ok {
		fmt.Fprintf(os.Stderr, "homestead: no command %q\n%s", args[0], usage)
		return 2
	}
	err := command(args[1:])
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.As(err, new(usageError)):
		fmt.Fprintf(os.Stderr, "homestead: %v\n%s", err, usage)
		return 2
	case errors.Is(err, errLogged):
		return 1
	case err != nil:
		fmt.Fprintf(os.Stderr, "homestead: %v\n", err)
		return 1
	}
	return 0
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
			fmt.Fprint(os.Stdout, usage)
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

// errLogged marks an error that runDaemon has written to its log file: run
// exits 1 with it, and does not print it to stderr again.
var errLogged = errors.New("homestead: the daemon wrote the error to its log file")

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
	var f *logfile.File
	if logFile != "" {
		// A rotation that fails once the log is open is reported on
		// stderr, which launchd writes to the crash log.
		if f, err = logfile.Open(logFile, logfile.Limit, os.Stderr); err != nil {
			return err
		}
		logTo = f
	}
	log := slog.New(slog.NewTextHandler(logTo, nil))
	if f != nil {
		// The error the daemon exits with goes to the log file, which is
		// rotated, and not to stderr, the crash log, which nothing rotates
		// (errLogged); unless it cannot be written there, or the file
		// cannot be closed: then run prints it all. It goes through the
		// handler, not log.Error, which drops the error of a failed write.
		defer func() {
			if err == nil {
				err = f.Close()
				return
			}
			exit := slog.NewRecord(time.Now(), slog.LevelError, "the daemon exits", 0)
			exit.Add("err", err)
			if failed := errors.Join(log.Handler().Handle(context.Background(), exit), f.Close()); failed != nil {
				err = errors.Join(err, failed)
				return
			}
			err = fmt.Errorf("%w: %w", errLogged, err)
		}()
	}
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
