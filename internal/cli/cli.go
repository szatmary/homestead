// Package cli is Homestead's command-line tool (spec §5): every command of
// the homestead binary but the node's own, `homestead daemon`,
// `storage-client`, `services`, `install` and `uninstall`, which
// cmd/homestead runs. It
// also holds what every command of the binary shares, the node's own too:
// the usage, the parser of a command line, --data-dir, the usage error, and
// the exit status of an error. Its files:
//   - cli.go: Run, the commands' table, the usage, how a command line is
//     parsed, and how a command's error makes the exit status;
//   - process.go: ProcessEnv, the Env of a process on this machine;
//   - input.go: what a command reads from standard input;
//   - answer.go: how a command reads the error of a call it made;
//   - local.go: the local commands, which call this machine's daemon on its
//     local socket: init, join, leave, status, reset-password, fix, and
//     secret-value, which Podman runs, and secret-file, which systemd runs;
//   - fix.go: homestead fix, which runs the commands that need root;
//   - sharefix.go: its step for network folders;
//   - status.go: how status shows the node;
//   - login.go: homestead login, which trusts a cluster by its CA's
//     fingerprint and saves a token for it;
//   - session.go: the admin session in which login makes the token;
//   - config.go: the saved login;
//   - remote.go: how the remote commands call the cluster's API, with the
//     saved token, over a client that trusts only the saved CA, and the
//     errors that every call of it shares;
//   - nodes.go, secrets.go, workloads.go, folders.go, devices.go, images.go,
//     tokens.go, sshkeys.go, settings.go, jobs.go: the remote commands: nodes
//     and node, secret, workload, folder, device, image, token, ssh-key,
//     setting, job;
//   - updates.go: homestead update, which updates Homestead itself and follows
//     the update to its end, and update check, status and stop;
//   - follow.go: how workload update and back follow a change to its end;
//   - recipes.go: the image recipes;
//   - mcp.go: homestead mcp, which serves an assistant the cluster's tools;
//   - nodelist.go: how nodes shows the cluster's nodes;
//   - show.go: what status and nodes show alike;
//   - enum.go: the flags whose value is one of the protos' enums.
package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/szatmary/homestead/internal/rootfix"
	"github.com/szatmary/homestead/internal/transport"
)

// Usage is the usage of the homestead binary: every command it takes, the
// node's own and the tool's, in one text, which cmd/homestead prints too;
// but secret-value, which Podman runs, and secret-file, which systemd runs,
// not people.
const Usage = `usage:
  homestead daemon [--data-dir DIR] [--listen IP:PORT] [--log-file FILE]
                                       run this machine's node, logging to stderr,
                                       or to FILE, which it rotates at 10 MiB
  homestead storage-client [--data-dir DIR] --run-dir DIR
                                       mount the folders of the node's
                                       containers in the run folder DIR;
                                       the daemon starts it
  homestead services [--data-dir DIR] [--listen IP:PORT]
                                       serve a leader-eligible node's services; the
                                       daemon runs it in their container
  sudo homestead install [--data-dir DIR]
                                       make the homestead account, and run the node as
                                       the system service, as that account
  sudo homestead uninstall
                                       stop running it as the system service

Local commands call this machine's daemon, with sudo. Each takes
[--data-dir DIR], the daemon's data directory.
  homestead init                       make a new cluster, with this node its first
                                       member
  homestead join [ADDRESS]             ask to join the cluster of the member at ADDRESS,
                                       HOST:PORT, or, with no ADDRESS, the one cluster
                                       on the local network; print the join code, and
                                       wait for the approval
  homestead leave [--force] [--destroy-cluster]
                                       take this node out of its cluster
  homestead status                     print this node's state, role, leader and peers
  homestead reset-password             print a new setup code, which sets a new admin
                                       password at the web page's setup form
  homestead fix [--yes]                show the commands this node needs root for
                                       (packages, low ports, devices, write access to
                                       network folders); run them once you agree, or at
                                       once with --yes

Remote commands call the cluster's API with the token that login saves.
  homestead login URL [--ca-fingerprint FINGERPRINT]
                                       trust the cluster at URL, https://HOST[:PORT]
                                       (port 7443 by default), once its CA is
                                       confirmed, and log in to it
  homestead mcp [--read-only]          serve the cluster's tools to an AI assistant, over
                                       standard input and output (MCP), which starts
                                       this command; --read-only offers only those that
                                       change nothing
  homestead nodes                      list the nodes, with their role, state and usage
  homestead node approve ID [--priority PRIORITY]
                                       admit a pending node; PRIORITY is prefer, normal,
                                       avoid or never, by default the one the node's
                                       machine suggests
  homestead node reject ID             refuse a pending node
  homestead node remove ID [--force]   take a node out of the cluster for good, once
                                       its containers with Cluster folders move off
                                       it; --force doesn't wait for them
  homestead node set ID [--name NAME] [--priority PRIORITY] [--builds yes|no]
                                       rename a node, change its priority, or set whether
                                       it builds images
  homestead secret set NAME            store the value read from standard input
  homestead secret list                list the secrets' names
  homestead secret rm NAME             delete a secret
  homestead workload add FILE [--replace]
                                       run the container a quadlet .container file
                                       defines, on the nodes its [Homestead] section
                                       allows. A file workload file printed replaces
                                       its container, unless that changed since; any
                                       other replaces one only with --replace
  homestead workload file NAME         print a container's file, to edit and add
  homestead workload list              list the containers, with their state on each node
  homestead workload remove NAME       stop and remove a container on the nodes that run it
  homestead workload stop NAME         stop a container on every node, until workload start
  homestead workload start NAME        start a stopped container again
  homestead workload restart NAME      restart each copy of a container
  homestead workload update NAME       download the image the container's tag names now
                                       to its nodes, then run it
  homestead workload back NAME         run the image from before the last update or back
  homestead folder list                list the network folders, with the ID that
                                       NetworkFolder= takes, what uses each, and
                                       what keeps nodes from using it
  homestead folder add NAME --node NODE --path PATH [--read-only]
                                       add a network folder, the folder at PATH on
                                       NODE, a node's name or ID
  homestead folder set NAME [--name N] [--node NODE] [--path PATH]
      [--read-only yes|no]             change what is given of a network folder
  homestead folder rm NAME             remove a network folder that no container
                                       uses; its files stay
  homestead device list                list the nodes' devices that are shared with
                                       containers, or can be
  homestead device share NODE PATH NAME
                                       share the device at PATH, as device list
                                       gives it, under NAME, for Device=
  homestead device unshare NAME        stop sharing a device; the containers that
                                       name it stop
  homestead recipe list                list the image recipes, git repositories, with
                                       their last builds
  homestead recipe build NAME [--tag GITTAG]
                                       build a recipe's main, or a git tag, into the
                                       cluster's registry, and print the build
  homestead recipe log NAME            follow a recipe's build, or print its last
  homestead recipe cancel NAME         end a recipe's build, and those queued
  homestead recipe deploy NAME TAG     have each container of the recipe's image
                                       run TAG
  homestead recipe source NAME URL [--secret SECRET]
                                       fetch a recipe from a git server: ssh:// or
                                       user@host:path, with a private key in SECRET,
                                       or https://, with a token if it is private;
                                       URL "" has the cluster host it
  homestead recipe rm NAME             delete a recipe; its images stay
  homestead image list                 list the images in the cluster's registry, with
                                       their sizes
  homestead image check                list which containers have a newer image
  homestead image rm REPOSITORY:TAG    delete an image's tag; the space its image alone
                                       used is freed an hour after the last push
  homestead token create NAME --scope read|write|shell
                                       make an API token, and print it, once
  homestead token list                 list the API tokens
  homestead token revoke ID            delete an API token
  homestead ssh-key add FILE [--name NAME]
                                       let the public key in FILE push and fetch the
                                       image recipes, over SSH on the cluster's git
                                       port (setting list)
  homestead ssh-key list               list the SSH public keys
  homestead ssh-key rm ID              delete an SSH public key
  homestead setting list               show the cluster's settings
  homestead setting set [--git-port PORT] [--services-port PORT] [--registry-port PORT]
                                       the port every node takes git over SSH on
  homestead job list                   list the scheduled jobs, with when each runs
                                       next and how its last run went
  homestead job set NAME --at "0 4 * * *" [--zone ZONE] PROCEDURE [REQUEST-JSON]
                                       have the cluster call PROCEDURE, as
                                       images/check, at those times (cron's five
                                       fields) in ZONE, by default this machine's
  homestead job rm NAME                delete a job
  homestead job pause NAME             stop a job from running, until job resume
  homestead job resume NAME            let a paused job run again
  homestead job run NAME               make a job's call now
  homestead update [--yes] [VERSION]   update Homestead on every machine, one at a
                                       time, to the newest release or VERSION, as
                                       v0.2.0, once you agree, or at once with
                                       --yes, and follow it to its end
  homestead update check               look for a newer release; change nothing
  homestead update status              show how the last update went
  homestead update stop                update no further machine
`

// Env is what Run takes from the process it runs in.
type Env struct {
	// DataDir is the data directory that --data-dir names by default: the
	// daemon's, whose local socket the local commands call.
	DataDir string
	// ConfigDir is the user's config directory, which holds the saved login
	// (config.go). Empty: the one os.UserConfigDir names, asked for only by
	// a command that needs the login, which fails with its error when it
	// names none.
	ConfigDir string
	// MCP serves the cluster's tools, called over conn, to an assistant that
	// writes to in and reads from out, until in ends: all of them, or only
	// those that change nothing. homestead mcp runs it. It comes from
	// cmd/homestead, so that homestead-fix, which runs as root by this
	// package, holds nothing of the MCP SDK.
	MCP func(conn *connect.Client, readOnly bool, in io.Reader, out io.Writer) error
	// Sleep is time.Sleep: how the commands that follow a change wait before
	// they ask the cluster again.
	Sleep func(time.Duration)
	// Now is time.Now: update tells by it how long the cluster gave no answer.
	Now func() time.Time
	// Dialer opens every connection the tool makes: to the local socket, and
	// to the cluster.
	Dialer transport.Dialer
	// IsTerminal says that standard input is a terminal: a password or a
	// secret's value is then read from it with echo off.
	IsTerminal bool
	// Linux says that this machine runs Linux; otherwise it is a Mac, on
	// which homestead fix fixes Podman and network folders alone.
	Linux bool
	// LookupEnv is os.LookupEnv: job set reads TZ through it.
	LookupEnv func(key string) (string, bool)
	// Root says that the tool runs as root, which homestead fix needs.
	Root bool
	// Run runs a command, an argument list, writing its output to out, and
	// returns its error. homestead fix runs the commands it shows through it.
	Run func(ctx context.Context, args []string, out io.Writer) error
	// FS is the machine's files, rooted at /, ACL reads a device node's
	// access ACL (devices.ReadACL), and LookPath is exec.LookPath, by which
	// homestead fix looks at the machine: it reads /etc/os-release, the
	// lowest port a process without root may listen on, the devices, the
	// rules file and the mounts, and looks for Podman, newuidmap, setfacl
	// and nvidia-ctk; on a Mac, for Podman at rootfix.MacPodmanPath. job set
	// reads the /etc/localtime link from it.
	FS       fs.FS
	ACL      func(path string) ([]byte, error)
	LookPath func(program string) (string, error)
	// OpenShareFolder opens a network folder and checks it, refusing the
	// system's own folders (rootfix.OpenShareFolder), and Account finds the
	// account that owns a file (rootfix.AccountOf): homestead fix opens
	// each network folder it gives write access to, and checks it, before it
	// asks, and grants the account the daemon runs as, by its socket's
	// owner, through the folder it opened.
	OpenShareFolder func(path string, ownDirs []string) (ShareFolder, error)
	Account         func(path string) (rootfix.Account, error)
	// ReadRecord reads root's record of the network folders the fix gave the
	// account access to (rootfix.Record), and UpdateRecord adds folders to
	// it and drops folders from it, as it is then (rootfix.Record.Update):
	// a later fix takes the access back from each that no writable network folder
	// has.
	ReadRecord   func() ([]string, error)
	UpdateRecord func(add, drop []string) error
	// WriteFile writes a file whole, with exactly the mode it is given,
	// which an earlier file's mode doesn't change: homestead fix writes the
	// files its fixes hold by it.
	WriteFile func(path string, text []byte, mode fs.FileMode) error
}

// Run runs the tool's command that args name, with stdin as its standard
// input, and returns the exit status, as Exit makes it from the command's
// error (Command).
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer, env Env) int {
	return Exit(Command(args, stdin, stdout, env), stderr)
}

// Command runs the tool's command that args name, with stdin as its
// standard input, and returns its error, whose text says what failed: a
// command line that names no command of the tool is a usage error, and an
// error marked ErrReported the command has printed already.
func Command(args []string, stdin io.Reader, stdout io.Writer, env Env) error {
	c := &invocation{stdin: stdin, in: bufio.NewReader(stdin), out: stdout, env: env}
	return c.run(args)
}

// Exit returns the exit status of a command of the homestead binary whose
// error is err, and prints err on stderr as the user is to see it:
//   - 0 for success, and for -h or --help, flag.ErrHelp, whose usage is
//     printed already;
//   - 1 for an error marked ErrReported, which its command reported already,
//     and which Exit does not print;
//   - 2 for a command line that its command does not take, printed with
//     the usage;
//   - 1 for any other error, printed.
func Exit(err error, stderr io.Writer) int {
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, ErrReported):
		return 1
	case errors.As(err, new(usageError)):
		fmt.Fprintf(stderr, "homestead: %v\n%s", err, Usage)
		return 2
	}
	fmt.Fprintf(stderr, "homestead: %v\n", err)
	return 1
}

// ShareFolder is a network folder that homestead fix opened and checked,
// held open until it has given the homestead account write access to it,
// or taken the access back (rootfix.ShareFolder).
type ShareFolder interface {
	Path() string    // with no symbolic links on it
	MountID() uint64 // on Linux, its mount's ID, as /proc/self/mountinfo has it
	KeepsACLs() (bool, error)
	Describe(account rootfix.Account) ([]string, error) // the grant, in lines
	Grant(account rootfix.Account) rootfix.Left
	// Within reports whether it is one of the folders at wanted, or in
	// one: a folder whose access is still needed.
	Within(wanted []string) (bool, error)
	DescribeRevoke(account rootfix.Account) []string // the revoke, in lines
	// Revoke takes the account's access back, but from the folders at
	// wanted, and all in them; it returns what it left as it was, and the
	// folders of wanted it met in the folder, which keep their access.
	Revoke(account rootfix.Account, wanted []string) (rootfix.Left, []string)
	Close() error
}

// ErrReported marks the error of a command that has reported it already, as
// the daemon does to its log file: Exit returns 1 for it, and does not print
// it again. A command marks its error with Reported.
var ErrReported = errors.New("the error is reported already")

// Reported returns err marked ErrReported, with err's own text, which says
// what failed.
func Reported(err error) error { return reportedError{err} }

// reportedError is an error marked ErrReported.
type reportedError struct{ err error }

func (e reportedError) Error() string   { return e.err.Error() }
func (e reportedError) Unwrap() []error { return []error{ErrReported, e.err} }

// invocation is one run of the tool: its standard streams, and its Env.
type invocation struct {
	stdin io.Reader     // standard input, as Run was given it: a terminal's file, when env.IsTerminal
	in    *bufio.Reader // standard input, read a line at a time (input.go)
	out   io.Writer     // standard output
	env   Env
}

// run runs the command that args name.
func (c *invocation) run(args []string) error {
	commands := c.commands()
	for n := min(2, len(args)); n > 0; n-- {
		if command, ok := commands[strings.Join(args[:n], " ")]; ok {
			return command(args[n:])
		}
	}
	switch {
	case len(args) == 0:
		return usageError{errors.New("name a command")}
	case args[0] == "-h", args[0] == "-help", args[0] == "--help":
		fmt.Fprint(c.out, Usage)
		return flag.ErrHelp
	case len(args) > 1 && isGroup(commands, args[0]):
		return usageError{fmt.Errorf("no command %q", args[0]+" "+args[1])}
	}
	return usageError{fmt.Errorf("no command %q", args[0])}
}

// commands are the tool's commands, by the one or two words that name them.
func (c *invocation) commands() map[string]func(args []string) error {
	return map[string]func([]string) error{
		"init":           c.initialize,
		"join":           c.join,
		"leave":          c.leave,
		"status":         c.status,
		"reset-password": c.resetPassword,
		"fix":            c.fix,
		"secret-value":   c.secretValue,
		"secret-file":    c.secretFile,

		"login":            c.login,
		"mcp":              c.mcp,
		"nodes":            c.nodes,
		"node approve":     c.approveNode,
		"node reject":      c.rejectNode,
		"node remove":      c.removeNode,
		"node set":         c.setNode,
		"secret set":       c.setSecret,
		"secret list":      c.listSecrets,
		"secret rm":        c.removeSecret,
		"workload add":     c.addWorkload,
		"workload file":    c.workloadFile,
		"workload list":    c.listWorkloads,
		"workload remove":  c.removeWorkload,
		"workload stop":    c.stopWorkload,
		"workload start":   c.startWorkload,
		"workload restart": c.restartWorkload,
		"workload update":  c.updateWorkload,
		"workload back":    c.takeBackWorkload,
		"folder list":      c.listFolders,
		"folder add":       c.addFolder,
		"folder set":       c.setFolder,
		"folder rm":        c.removeFolder,
		"device list":      c.listDevices,
		"device share":     c.shareDevice,
		"device unshare":   c.unshareDevice,
		"recipe list":      c.listRecipes,
		"recipe build":     c.buildRecipe,
		"recipe log":       c.recipeLog,
		"recipe cancel":    c.cancelRecipe,
		"recipe deploy":    c.deployRecipe,
		"recipe source":    c.sourceRecipe,
		"recipe rm":        c.removeRecipe,
		"image list":       c.listImages,
		"image check":      c.checkImages,
		"image rm":         c.removeImage,
		"token create":     c.createToken,
		"token list":       c.listTokens,
		"token revoke":     c.revokeToken,
		"setting list":     c.listSettings,
		"setting set":      c.setSettings,
		"ssh-key add":      c.addSSHKey,
		"ssh-key list":     c.listSSHKeys,
		"ssh-key rm":       c.removeSSHKey,
		"job list":         c.listJobs,
		"job set":          c.setJob,
		"job rm":           c.removeJob,
		"job pause":        c.pauseJob,
		"job resume":       c.resumeJob,
		"job run":          c.runJob,
		"update":           c.update,
		"update check":     c.checkUpdate,
		"update status":    c.updateStatus,
		"update stop":      c.stopUpdate,
	}
}

// isGroup reports whether word is the first of the two words of a command.
func isGroup(commands map[string]func([]string) error, word string) bool {
	for name := range commands {
		if strings.HasPrefix(name, word+" ") {
			return true
		}
	}
	return false
}

// usageError is a command line that its command does not take.
type usageError struct{ Err error }

func (e usageError) Error() string { return e.Err.Error() }
func (e usageError) Unwrap() error { return e.Err }

// Operand is the one argument besides its flags that a command takes, if
// any.
type Operand struct {
	// Name is the operand's name, as the usage gives it: ID, for one. Empty
	// for a command that takes no operand.
	Name string
	// Optional says that the command may be given no operand.
	Optional bool
}

// NoOperand is the operand of a command that takes none.
var NoOperand = Operand{}

// Parse parses args, the arguments of command, into the flags that define
// sets, and returns the operand, the one argument that is not a flag, which
// may stand before, among or after the flags; "" when an optional operand is
// not given. It returns a usage error, which names command, for a flag that
// define does not define, and unless args hold the operand that command
// takes. -h or --help prints the usage on stdout, and returns flag.ErrHelp.
func Parse(stdout io.Writer, command string, args []string, want Operand, define func(*flag.FlagSet)) (string, error) {
	operands, err := parseArgs(stdout, command, args, define)
	switch {
	case err != nil:
		return "", err
	case want.Name == "" && len(operands) > 0:
		return "", usageError{fmt.Errorf("%s takes no argument %q", command, operands[0])}
	case len(operands) > 1:
		return "", usageError{fmt.Errorf("%s takes one %s, and was given %q too", command, want.Name, operands[1])}
	case len(operands) == 1:
		return operands[0], nil
	case want.Name != "" && !want.Optional:
		return "", usageError{fmt.Errorf("%s needs its %s", command, want.Name)}
	}
	return "", nil
}

// parseArgs parses args, the arguments of command, into the flags that
// define sets, and returns the operands, those that are not flags, in order,
// as Parse says.
func parseArgs(stdout io.Writer, command string, args []string, define func(*flag.FlagSet)) ([]string, error) {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	define(flags)
	var operands []string
	for {
		if err := flags.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprint(stdout, Usage)
				return nil, err
			}
			return nil, usageError{fmt.Errorf("%s: %w", command, err)}
		}
		if flags.NArg() == 0 {
			break
		}
		operands = append(operands, flags.Arg(0))
		args = flags.Args()[1:]
	}
	return operands, nil
}

// parse parses the arguments of command, a command of the tool, as Parse
// does, with the usage, for -h, on the invocation's standard output.
func (c *invocation) parse(command string, args []string, want Operand, define func(*flag.FlagSet)) (string, error) {
	return Parse(c.out, command, args, want, define)
}

// noFlags defines no flag.
func noFlags(*flag.FlagSet) {}

// DataDirFlag defines --data-dir on flags, into dir, by default def: the
// node's data directory (spec §6), which the daemon keeps, and whose local
// socket the local commands call.
func DataDirFlag(flags *flag.FlagSet, dir *string, def string) {
	flags.StringVar(dir, "data-dir", def, "the node's data directory")
}
