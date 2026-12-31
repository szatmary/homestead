// Command homestead is the Homestead cluster node and its command-line tool
// (spec §5). The node's own commands are here: `homestead daemon` runs the
// node, `homestead storage-client` the process that mounts its containers'
// folders, which the daemon starts, `homestead services` the services that
// the daemon runs in their own container on a leader-eligible node, and
// `homestead install` and
// `homestead uninstall` make it this machine's system service, and stop it
// being one. Every other command line is the tool's, which package cli runs.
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
	"path/filepath"
	"runtime/debug"
	"strconv"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/szatmary/homestead/internal/ca"
	"github.com/szatmary/homestead/internal/cli"
	"github.com/szatmary/homestead/internal/clock"
	"github.com/szatmary/homestead/internal/daemon"
	"github.com/szatmary/homestead/internal/discovery"
	"github.com/szatmary/homestead/internal/logfile"
	"github.com/szatmary/homestead/internal/mcpstdio"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/nodeinfo"
	"github.com/szatmary/homestead/internal/podmancmd"
	"github.com/szatmary/homestead/internal/records"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/release"
	"github.com/szatmary/homestead/internal/service"
	"github.com/szatmary/homestead/internal/services"
	"github.com/szatmary/homestead/internal/servicesctl"
	"github.com/szatmary/homestead/internal/storage"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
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
		"daemon":         runDaemon,
		"storage-client": runStorageClient,
		"services":       runServices,
		"install":        install,
		"uninstall":      uninstall,
	}
	var command func([]string) error
	if len(args) > 0 {
		command = commands[args[0]]
	}
	if command == nil {
		env := cli.ProcessEnv(discovery.NewDialer())
		env.MCP = serveMCP
		return cli.Run(args, os.Stdin, os.Stdout, os.Stderr, env)
	}
	return cli.Exit(command(args[1:]), os.Stderr)
}

// serveMCP is the cli.Env.MCP of this binary: its assistants are told its
// version.
func serveMCP(conn *connect.Client, readOnly bool, in io.Reader, out io.Writer) error {
	version, err := release.VersionFrom(debug.ReadBuildInfo())
	if err != nil {
		return err
	}
	return mcpstdio.Server(version)(conn, readOnly, in, out)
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
			err = cli.Reported(err)
		}()
	}
	version, err := release.VersionFrom(debug.ReadBuildInfo())
	if err != nil {
		return err
	}
	log.Info("starting", "version", version)
	// The data directory before anything that reads it or writes in it: the
	// facts' disk probe, the services' token, the daemon's files.
	if err := nodefiles.PrepareDir(dataDir); err != nil {
		return err
	}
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
	engine, err := podman.New(dataDir)
	if err != nil {
		return fmt.Errorf("set up the container engine: %w", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find the daemon's own executable: %w", err)
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return fmt.Errorf("find the daemon's own executable: %w", err)
	}
	runner := podmancmd.New()
	supervisor, err := servicesctl.New(dataDir, servicesctl.Binary(exe), runner, log)
	if err != nil {
		return fmt.Errorf("set up the services container: %w", err)
	}
	d, err := daemon.New(daemon.Config{
		DataDir:    dataDir,
		ListenAddr: listen,
		Hostname:   hostname,
		Facts:      facts,
		Version:    version,
		DataLevel:  records.DataLevel,
		Clock:      clock.Real(),
		Dialer:     discovery.NewDialer(),
		Listen:     func(addr string) (net.Listener, error) { return net.Listen("tcp", addr) },
		ListenPacket: func(addr string) (net.PacketConn, error) {
			return net.ListenPacket("udp", addr)
		},
		Discoverer:     lan,
		GPU:            nodeinfo.DetectGPU(),
		Engine:         engine,
		WebProbe:       workload.ProbeHTTP,
		Podman:         runner,
		Registry:       &registry.Client{HTTP: &http.Client{}, Scheme: "https", Log: log},
		StorageClient:  storage.NewLocalClient(dataDir),
		FixHelper:      daemon.RunFixHelper,
		Releases:       release.GitHub(),
		CheckUpdatable: updatable(dataDir),
		Services:       supervisor,
		Log:            log,
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return d.Run(ctx)
}

// runStorageClient is `homestead storage-client`: it runs the storage-client
// of the node whose data directory --data-dir names, with its mount points in
// the run directory --run-dir names, until it is interrupted or terminated
// (storage.RunClient). The daemon starts it, as a systemd user service of
// its own, naming both, and talks to it on its socket.
func runStorageClient(args []string) error {
	var dataDir, runDir string
	if err := parse("storage-client", args, func(flags *flag.FlagSet) {
		dataDirFlag(flags, &dataDir)
		flags.StringVar(&runDir, "run-dir", "", "the folder of the mount points, which the daemon names")
	}); err != nil {
		return err
	}
	if !filepath.IsAbs(runDir) {
		return fmt.Errorf("storage-client: --run-dir %q is not an absolute path: the daemon names the folder", runDir)
	}
	dataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return storage.RunClient(ctx, dataDir, runDir, discovery.NewDialer(), slog.New(slog.NewTextHandler(os.Stderr, nil)))
}

// runServices is `homestead services`: the services of a leader-eligible
// node, which serve on --listen until they are interrupted or terminated
// (services.Run). The node's daemon runs it in the container
// homestead-services (servicesctl), from an image made of the daemon's
// binary, and hands it in its environment the token its calls carry, the
// certificate and key the services serve their port with, and the cluster
// CA certificate. The services answer the tag of that image, and the
// version of this binary.
func runServices(args []string) error {
	var dataDir, listen string
	if err := parse("services", args, func(flags *flag.FlagSet) {
		flags.StringVar(&dataDir, "data-dir", "/data", "the folder the services keep their data in: the container's volume")
		flags.StringVar(&listen, "listen", ":"+strconv.Itoa(transport.DefaultServicesPort), "the address the services listen on: IP:PORT, or :PORT for every address")
	}); err != nil {
		return err
	}
	binary, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find this binary: %w", err)
	}
	tag, err := servicesctl.ImageTag(binary)
	if err != nil {
		return fmt.Errorf("the tag of this binary's image: %w", err)
	}
	version, err := release.VersionFrom(debug.ReadBuildInfo())
	if err != nil {
		return err
	}
	if err := services.LoadFallbackRoots(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return services.Run(ctx, listen, services.Config{
		DataDir:   dataDir,
		Token:     os.Getenv("HOMESTEAD_SERVICES_TOKEN"),
		TLS:       []byte(os.Getenv("HOMESTEAD_SERVICES_TLS")),
		ImageTag:  tag,
		Version:   version,
		DaemonURL: services.DaemonURL,
		ClusterCA: []byte(os.Getenv("HOMESTEAD_CLUSTER_CA")),
		Log:       slog.New(slog.NewTextHandler(os.Stderr, nil)),
	})
}

// install is `homestead install`: it sets up the homestead account, and makes
// this binary's daemon the system service, run as that account, with the data
// directory that --data-dir names. With --put it first puts the programs beside
// this one in place (service.PutAndInstall): install.sh runs it so, and
// homestead-fix with --not-older-than too. The homestead-fix of an earlier
// release runs this one's, so both flags stay as they are.
func install(args []string) error {
	var dataDir, notOlderThan string
	var put bool
	if err := parse("install", args, func(flags *flag.FlagSet) {
		dataDirFlag(flags, &dataDir)
		flags.BoolVar(&put, "put", false, "first put the programs in this one's folder, which must be in "+service.BinDir+", in "+service.BinDir)
		flags.StringVar(&notOlderThan, "not-older-than", "", "with --put: change nothing if this release is older than this version, or than what is installed")
	}); err != nil {
		return err
	}
	if notOlderThan != "" && !put {
		return errors.New("install: --not-older-than goes with --put")
	}
	if err := checkRoot("install"); err != nil {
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
	host, err := systemHost()
	if err != nil {
		return err
	}
	if put {
		return service.PutAndInstall(context.Background(), host, binary, notOlderThan, dataDir)
	}
	return service.Install(context.Background(), host, binary, dataDir)
}

// uninstall is `homestead uninstall`: it removes the system service, and
// leaves the account and the data directory, its home, and says how to
// remove them.
func uninstall(args []string) error {
	if err := parse("uninstall", args, func(*flag.FlagSet) {}); err != nil {
		return err
	}
	if err := checkRoot("uninstall"); err != nil {
		return err
	}
	host, err := systemHost()
	if err != nil {
		return err
	}
	return service.Uninstall(context.Background(), host)
}

// updatable returns the daemon's Config.CheckUpdatable: homestead-fix updates
// the machine's service alone, whose data directory is the default one.
func updatable(dataDir string) func(context.Context) error {
	return func(ctx context.Context) error {
		if dataDir != nodefiles.DefaultDir() {
			return errors.New("its data isn't in the default folder: update it by hand")
		}
		host, err := systemHost()
		if err != nil {
			return err
		}
		return host.CheckUpdatable(ctx, 0)
	}
}

// checkRoot refuses command unless it runs as root, which alone may change
// the machine's accounts and services.
func checkRoot(command string) error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("homestead %s changes the machine's accounts and services, and must run as root: run it with sudo", command)
	}
	return nil
}

// systemHost is this machine, as service changes it: its own paths, its
// commands, this process's standard output, and this binary's release.
func systemHost() (service.Host, error) {
	version, err := release.VersionFrom(debug.ReadBuildInfo())
	if err != nil {
		return service.Host{}, err
	}
	return service.Host{
		Run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).CombinedOutput()
		},
		Out:            os.Stdout,
		Version:        version,
		ProgramVersion: release.ProgramVersion,
	}, nil
}
