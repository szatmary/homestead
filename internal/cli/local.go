package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/nodefiles"
)

// The local commands (spec §5) call this machine's daemon, LocalService, on
// its local socket, which only the daemon's account and root can open. Each
// branches on the Connect codes that local.proto gives its call, never on a
// message's text.

// daemonClient calls this machine's daemon, for the local commands.
type daemonClient struct {
	dir    string // the daemon's data directory
	socket string // the local socket's path
	local  pbconnect.LocalServiceClient
	client *http.Client
}

// localDaemon parses the arguments of command, a local command, with
// --data-dir among its flags, and returns the daemon whose data directory
// that names, and the operand.
func (c *invocation) localDaemon(command string, args []string, want Operand, define func(*flag.FlagSet)) (*daemonClient, string, error) {
	var dir string
	arg, err := c.parse(command, args, want, func(flags *flag.FlagSet) {
		DataDirFlag(flags, &dir, c.env.DataDir)
		define(flags)
	})
	if err != nil {
		return nil, "", err
	}
	return c.daemonAt(dir), arg, nil
}

// daemonAt returns a client of the daemon whose data directory is dir, on
// its local socket.
func (c *invocation) daemonAt(dir string) *daemonClient {
	socket := nodefiles.SocketPath(dir)
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return c.env.Dialer.DialContext(ctx, "unix", socket)
		},
	}}
	local := pbconnect.NewLocalServiceClient(connect.NewClient(connecthttp.NewTransport(client, "http://homestead")))
	return &daemonClient{dir: dir, socket: socket, local: local, client: client}
}

// close closes the connections to the daemon.
func (d *daemonClient) close() { d.client.CloseIdleConnections() }

// fail returns err, from a call to the daemon, as the user is told it, when
// the call's own codes did not explain it: the daemon's own message, which
// names the daemon's state for a call the state does not allow; or, when no
// answer came, that the daemon could not be reached.
func (d *daemonClient) fail(err error) error {
	a, ok := answer(err)
	if !ok {
		return fmt.Errorf("no answer from this machine's daemon on its socket %s: is the daemon running, and did you run it with sudo? %w", d.socket, err)
	}
	return errors.New(a.Message())
}

// initialize is `homestead init`: it makes a new cluster with this node its
// first member.
func (c *invocation) initialize(args []string) error {
	d, _, err := c.localDaemon("init", args, NoOperand, noFlags)
	if err != nil {
		return err
	}
	defer d.close()
	if _, err := d.local.Init(context.Background(), &pb.LocalServiceInitRequest{}); err != nil {
		return d.fail(err)
	}
	fmt.Fprint(c.out, "This node is the first member of a new cluster, and leads it.\nIts web page, at this node's port, needs no password until you set one there.\n")
	return nil
}

// resetPassword is `homestead reset-password`: it prints a new setup code.
func (c *invocation) resetPassword(args []string) error {
	d, _, err := c.localDaemon("reset-password", args, NoOperand, noFlags)
	if err != nil {
		return err
	}
	defer d.close()
	resp, err := d.local.ResetPassword(context.Background(), &pb.LocalServiceResetPasswordRequest{})
	if err != nil {
		if a, ok := answer(err); ok && a.Code() == connect.CodeUnavailable {
			return fmt.Errorf("no leader can be reached, and only the leader makes a setup code: %s", a.Message())
		}
		return d.fail(err)
	}
	fmt.Fprintf(c.out, "Setup code: %s\nEnter the setup code at the web page's setup form to set a new admin password. It replaces any earlier code.\n", resp.GetSetupCode())
	return nil
}

// secretValue is `homestead secret-value NAME`, which Podman runs, as the
// lookup of the shell driver, at each start of a container that names the
// secret NAME: it writes the value that this machine's daemon gives,
// exactly, to stdout, which Podman takes as the value, and nothing else.
// The daemon's refusal is its words as they come, which the container's log
// shows, as "the value of NAME is lost: set it again"; none holds a value.
func (c *invocation) secretValue(args []string) error {
	d, name, err := c.localDaemon("secret-value", args, Operand{Name: "NAME"}, noFlags)
	if err != nil {
		return err
	}
	defer d.close()
	resp, err := d.local.SecretValue(context.Background(), &pb.LocalServiceSecretValueRequest{Name: name})
	if err != nil {
		return d.fail(err)
	}
	_, err = c.out.Write(resp.GetValue())
	return err
}

// secretFile is `homestead secret-file NAME PATH MODE`, which systemd runs,
// as an ExecStartPre= of a container's unit, before each start of a
// container that gets the secret NAME as a file: it writes the value that
// this machine's daemon gives, exactly, into PATH, with MODE, and nothing to
// stdout. PATH is a file of a container's folder of secret files, which is
// in RAM (nodefiles.SecretsDir), and MODE is 1 to 4 octal digits up to 0777.
// The daemon's refusal is its words as they come, as secretValue's are.
func (c *invocation) secretFile(args []string) error {
	var dir string
	operands, err := parseArgs(c.out, "secret-file", args, func(flags *flag.FlagSet) {
		DataDirFlag(flags, &dir, c.env.DataDir)
	})
	if err != nil {
		return err
	}
	if len(operands) != 3 {
		return usageError{errors.New("secret-file takes NAME PATH MODE")}
	}
	name, path := operands[0], operands[1]
	mode, err := parseFileMode(operands[2])
	if err != nil {
		return err
	}
	if err := checkSecretFilePath(path); err != nil {
		return err
	}
	d := c.daemonAt(dir)
	defer d.close()
	resp, err := d.local.SecretValue(context.Background(), &pb.LocalServiceSecretValueRequest{Name: name})
	if err != nil {
		return d.fail(err)
	}
	return replaceFile(path, resp.GetValue(), mode)
}

// parseFileMode returns the mode of a secret file that s writes.
func parseFileMode(s string) (fs.FileMode, error) {
	mode, err := strconv.ParseUint(s, 8, 32)
	if len(s) > 4 || err != nil || mode > uint64(fs.ModePerm) {
		return 0, fmt.Errorf("the mode %q is not 1 to 4 octal digits, from 0000 to 0777", s)
	}
	return fs.FileMode(mode), nil
}

// checkSecretFilePath refuses path unless it is a file directly in a
// container's folder of secret files, in this account's runtime folder
// ($XDG_RUNTIME_DIR), so that a value is written nowhere else.
func checkSecretFilePath(path string) error {
	runtime := os.Getenv("XDG_RUNTIME_DIR")
	if runtime == "" {
		return errors.New("XDG_RUNTIME_DIR is not set: the homestead account's systemd sets it")
	}
	dir := filepath.Dir(path)
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || dir != nodefiles.SecretsDir(nodefiles.RunDir(runtime), filepath.Base(dir)) {
		return fmt.Errorf("%s is not a file in a container's folder of secret files", path)
	}
	return nil
}

// replaceFile writes content, exactly, to the file at path, with mode,
// whatever the umask, in place of any file there: atomically, by way of a
// temporary file beside it, which is removed if the write fails. It does not
// sync: the folder is in RAM.
func replaceFile(path string, content []byte, mode fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".secret-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	_, err = tmp.Write(content)
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// status is `homestead status`: it prints this node's state, role, leader and
// peers, and every problem the daemon reports (status.go); and this node's
// clock, which is this machine's, where the tool runs beside the daemon.
func (c *invocation) status(args []string) error {
	d, _, err := c.localDaemon("status", args, NoOperand, noFlags)
	if err != nil {
		return err
	}
	defer d.close()
	resp, err := d.local.Status(context.Background(), &pb.LocalServiceStatusRequest{})
	if err != nil {
		return d.fail(err)
	}
	return printStatus(c.out, time.Now(), resp)
}

// leave is `homestead leave`: it takes this node out of its cluster, and
// says what came of it, for each answer of local.proto's Leave table.
func (c *invocation) leave(args []string) error {
	var force, destroyCluster bool
	d, _, err := c.localDaemon("leave", args, NoOperand, func(flags *flag.FlagSet) {
		flags.BoolVar(&force, "force", false, "leave even when the leader cannot be reached, or this node's containers with Cluster folders cannot move off it first")
		flags.BoolVar(&destroyCluster, "destroy-cluster", false, "on the last leader-eligible node, delete the cluster for good")
	})
	if err != nil {
		return err
	}
	defer d.close()
	resp, err := d.local.Leave(context.Background(), &pb.LocalServiceLeaveRequest{Force: force, DestroyCluster: destroyCluster})
	if err != nil {
		return d.leaveError(err)
	}
	switch {
	case resp.GetForced():
		fmt.Fprintln(c.out, "This node deleted its files without its cluster confirming its removal: remove it on the web page, where it shows as offline until you do.")
	case !resp.GetConfirmed():
		fmt.Fprintln(c.out, "This node led its cluster. Its removal is written, but not yet confirmed by a leader-eligible node: the node keeps its files until one confirms it, and then finishes leaving on its own. There is no need to run leave again.")
	case destroyCluster:
		fmt.Fprintln(c.out, "The cluster is destroyed: this node was its last leader-eligible node. The node is uninitialized.")
	default:
		fmt.Fprintln(c.out, "This node left its cluster, and is uninitialized.")
	}
	return nil
}

// leaveError is the error of a leave that the daemon refused, as the user is
// told it, for each code of local.proto's Leave table.
func (d *daemonClient) leaveError(err error) error {
	a, ok := answer(err)
	if !ok {
		return d.fail(err)
	}
	switch a.Code() {
	case connect.CodeUnavailable:
		return fmt.Errorf("the leader cannot be reached, so this node is still a member (%s). homestead leave --force deletes this node's files anyway, without the cluster recording its removal: the node then shows as offline on the web page until you remove it there", a.Message())
	case connect.CodeAborted:
		if notMoved(a) {
			return fmt.Errorf("this node is still a member: %s. You may retry homestead leave; homestead leave --force leaves anyway, and loses what this node's containers with Cluster folders wrote that no other copy took", a.Message())
		}
		return fmt.Errorf("the hand-off to another leader-eligible node timed out: this node is still a member, and leads. You may retry homestead leave (%s)", a.Message())
	case connect.CodePermissionDenied:
		return errors.New("this is the cluster's last leader-eligible node, so leaving would end the cluster. homestead leave --destroy-cluster deletes the cluster for good: its store, its CA, and every secret in it")
	case connect.CodeInvalidArgument:
		return fmt.Errorf("--destroy-cluster is only for the cluster's last leader-eligible node, and this node is not it: run homestead leave without it (%s)", a.Message())
	}
	return d.fail(err)
}

// join is `homestead join [ADDRESS]`: it asks to join the cluster of the
// member at ADDRESS, or, with no ADDRESS, the one cluster that the daemon
// finds on the local network; prints the join code, and each problem that
// the daemon's join meets as it keeps trying, and waits for the outcome. The
// join lasts as long as the call: an interrupt, Ctrl-C, ends the call, and so
// abandons the join, unless an approval arrives as it ends (local.proto).
func (c *invocation) join(args []string) (err error) {
	d, address, err := c.localDaemon("join", args, Operand{Name: "ADDRESS", Optional: true}, noFlags)
	if err != nil {
		return err
	}
	defer d.close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stream, err := d.local.Join(ctx, &pb.LocalServiceJoinRequest{Address: address})
	if err != nil {
		return d.joinError(ctx, stop, address, err)
	}
	defer func() { err = errors.Join(err, stream.Close()) }()
	codes := 0
	for {
		msg, err := stream.Receive()
		switch {
		case errors.Is(err, io.EOF):
			return errors.New("the daemon ended the join with no outcome")
		case err != nil:
			return d.joinError(ctx, stop, address, err)
		}
		switch event := msg.GetEvent().(type) {
		case *pb.LocalServiceJoinResponse_Code:
			if codes > 0 {
				fmt.Fprintln(c.out, "The join started over, with a new code.")
			}
			codes++
			fmt.Fprintf(c.out, "Join code: %s\nCheck that the web page shows the same code for this machine's pending node, then approve it there, or with homestead node approve. Waiting for the approval...\n", event.Code)
		case *pb.LocalServiceJoinResponse_Problem:
			fmt.Fprintf(c.out, "Problem: %s\nThe join keeps trying, as a member may be restarting. Ctrl-C stops it, and abandons the join.\n", event.Problem)
		case *pb.LocalServiceJoinResponse_Outcome:
			return c.joinOutcome(event.Outcome)
		case *pb.LocalServiceJoinResponse_ClustersFound:
			return clustersFound(event.ClustersFound)
		default:
			return fmt.Errorf("the daemon sent a join message this tool does not know: %v", msg)
		}
	}
}

// joinOutcome says how a join ended.
func (c *invocation) joinOutcome(outcome *pb.JoinOutcome) error {
	switch outcome.GetState() {
	case pb.JoinState_JOIN_STATE_APPROVED:
		fmt.Fprintln(c.out, "Approved: this node is a member of the cluster.")
		if outcome.GetReason() != "" {
			fmt.Fprintln(c.out, outcome.GetReason())
		}
		return nil
	case pb.JoinState_JOIN_STATE_REJECTED:
		return fmt.Errorf("the join was refused: %s. This node is uninitialized again", outcome.GetReason())
	}
	return fmt.Errorf("the daemon ended the join with the outcome %v, which local.proto never sends", outcome.GetState())
}

// clustersFound is the error of a join with no address that found more than
// one cluster on the local network: it lists them, with a member's address
// for each, to join again with.
func clustersFound(found *pb.ClustersFound) error {
	list := ""
	for _, cluster := range found.GetClusters() {
		list += fmt.Sprintf("\n  %s  cluster %s", cluster.GetAddress(), cluster.GetCaFingerprint())
	}
	return fmt.Errorf("more than one cluster answered on the local network, so this node joined none: run homestead join again with ADDRESS, the HOST:PORT of a member of the one to join:%s", list)
}

// joinError is the error of a join that ended without an outcome, as the
// user is told it. address is the join's ADDRESS, "" for none. If ctx ended,
// as an interrupt ends it, the join was interrupted, and stop stops taking
// interrupts. A join with no address that finds no cluster ends with
// NotFound (local.proto), which says what to do instead; any other error is
// the daemon's (fail).
func (d *daemonClient) joinError(ctx context.Context, stop context.CancelFunc, address string, err error) error {
	if ctx.Err() != nil {
		stop() // a second interrupt ends the tool, as it ends any other
		return d.interrupted()
	}
	if a, ok := answer(err); ok && address == "" && a.Code() == connect.CodeNotFound {
		return errors.New("no cluster answered on the local network, so this node joined none: run homestead join again with ADDRESS, the HOST:PORT of a member of the cluster to join")
	}
	return d.fail(err)
}

// interrupted is the error of a join that an interrupt ended. The join is
// abandoned, unless an approval arrived as it ended, which completes it all
// the same (local.proto): so it says the state that the daemon is in once it
// has ended the join.
func (d *daemonClient) interrupted() error {
	state, err := d.stateAfterJoin()
	if err != nil {
		return fmt.Errorf("interrupted, and this node's state cannot be read: %w", d.fail(err))
	}
	switch state {
	case pb.DaemonState_DAEMON_STATE_UNINITIALIZED:
		return errors.New("interrupted: the join is abandoned, and this node is uninitialized")
	case pb.DaemonState_DAEMON_STATE_MEMBER:
		return errors.New("interrupted, but the approval arrived as the join ended: this node is a member of the cluster")
	case pb.DaemonState_DAEMON_STATE_JOINING:
		return fmt.Errorf("interrupted, and the daemon is still JOINING %v later. homestead status shows how the join ends: uninitialized, or a member if an approval arrives meanwhile", joinEnding)
	default:
		return fmt.Errorf("interrupted, and the daemon reports the state %v, which local.proto never sends", state)
	}
}

// joinEnding bounds the wait for the daemon to end a join whose call ended,
// which it does in moments.
const joinEnding = 10 * time.Second

// stateAfterJoin returns the daemon's state once it is no longer JOINING,
// or, after joinEnding, JOINING.
func (d *daemonClient) stateAfterJoin() (pb.DaemonState, error) {
	for deadline := time.Now().Add(joinEnding); ; time.Sleep(50 * time.Millisecond) {
		status, err := d.local.Status(context.Background(), &pb.LocalServiceStatusRequest{})
		if err != nil {
			return pb.DaemonState_DAEMON_STATE_UNSPECIFIED, err
		}
		if status.GetState() != pb.DaemonState_DAEMON_STATE_JOINING || time.Now().After(deadline) {
			return status.GetState(), nil
		}
	}
}
