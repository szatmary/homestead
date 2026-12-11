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
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/cli"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/discovery"
	"github.com/szatmary/homestead/internal/fixrun"
	"github.com/szatmary/homestead/internal/logfile"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/service"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload/podman"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// run runs the command that args name, and returns the exit status, as
// cli.Exit makes it from the command's error. A command line that names none
// of the node's own commands is the tool's, which cli.Run runs.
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
	return cli.Exit(command(args[1:]), os.Stderr)
}

// toolEnv is the command-line tool's Env, from this process: the system's
// data directory, the user's config directory, which the tool asks
// os.UserConfigDir for when a command needs it (cli.Env), the network, on
// which a .local name is resolved by mDNS (discovery.Dialer), and whether
// standard input is a terminal.
func toolEnv() cli.Env {
	return cli.Env{
		DataDir:    nodefiles.DefaultDir(),
		Dialer:     discovery.NewDialer(),
		IsTerminal: term.IsTerminal(int(os.Stdin.Fd())),
	}
}

// parse parses args, the arguments of command, one of the node's own
// commands, none of which takes an operand, into the flags that define sets,
// as every command of the binary is parsed (cli.Parse).
func parse(command string, args []string, define func(*flag.FlagSet)) error {
	_, err := cli.Parse(os.Stdout, command, args, cli.NoOperand, define)
	return err
}

// dataDirFlag defines --data-dir on flags, into dir, defaulting to this
// system's data directory (spec §6).
func dataDirFlag(flags *flag.FlagSet, dir *string) {
	cli.DataDirFlag(flags, dir, nodefiles.DefaultDir())
}

// runDaemon is `homestead daemon`: it runs this machine's node until it is
// interrupted or terminated.
func runDaemon(args []string) (err error) {
	var dataDir, listen, logFile string
	if err := parse("daemon", args, func(flags *flag.FlagSet) {
		dataDirFlag(flags, &dataDir)
		flags.StringVar(&listen, "listen", fmt.Sprintf(":%d", transport.DefaultPort), "the address of the node's one port: IP:PORT, or :PORT to listen on every address of the machine")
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
		// (cli.ErrReported); unless it cannot be written there, or the file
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
			err = fmt.Errorf("%w: %w", cli.ErrReported, err)
		}()
	}
	version, err := versionFrom(debug.ReadBuildInfo())
	if err != nil {
		return err
	}
	log.Info("starting", "version", version)
	host, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("read the machine's hostname: %w", err)
	}
	hostname, err := ca.HostnameLabel(host)
	if err != nil {
		return err
	}
	facts, err := nodeinfo.ReadFacts(log, dataDir)
	if err != nil {
		return err
	}
	lan, err := discovery.NewMDNS(log)
	if err != nil {
		return err
	}
	account, err := fixAccount()
	if err != nil {
		return err
	}
	d, err := daemon.New(daemon.Config{
		DataDir:    dataDir,
		ListenAddr: listen,
		Hostname:   hostname,
		Facts:      facts,
		Version:    version,
		Clock:      clock.Real(),
		Dialer:     discovery.NewDialer(),
		Listen:     func(addr string) (net.Listener, error) { return net.Listen("tcp", addr) },
		Discoverer: lan,
		GPU:        nodeinfo.DetectGPU(),
		Engine:     podman.New(),
		Registry:   &registry.Client{HTTP: &http.Client{}, Scheme: "https"},
		FixAccount: account,
		Log:        log,
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return d.Run(ctx)
}

// fixAccount returns the account this daemon runs as, which says how a
// Doctor fix's commands run (daemon.Config.FixAccount): whether it is root,
// its name, and the path of the machine's sudo, "" if it has none.
func fixAccount() (fixrun.Account, error) {
	u, err := user.Current()
	if err != nil {
		return fixrun.Account{}, fmt.Errorf("find the account this daemon runs as: %w", err)
	}
	sudo, err := exec.LookPath("sudo")
	if errors.Is(err, exec.ErrNotFound) {
		sudo = ""
	} else if err != nil {
		return fixrun.Account{}, fmt.Errorf("look for sudo: %w", err)
	}
	return fixrun.Account{Root: os.Geteuid() == 0, Name: u.Username, Sudo: sudo}, nil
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
