package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/doctor"
	"github.com/szatmary/homestead/internal/fixrun"
	"github.com/szatmary/homestead/internal/membership"
	"github.com/szatmary/homestead/internal/transport"
)

// A Doctor fix runs on the node whose check it is for (spec §6.13): the
// commands that its own Doctor's latest run gives the check, never commands
// a request sends. The public API's RunFix and FixRun, which only a node that
// holds a store serves, reach that node: this node's own runner if the fix
// is for it, and otherwise the member's, over PeerService (fixService). Every
// member serves those calls, a worker too.

const (
	// fixTimeout is a fix's run's time limit.
	fixTimeout = 30 * time.Minute
	// fixOutputLimit is how much of a run's output is kept: its last 64 KiB.
	fixOutputLimit = 64 << 10
	// fixStartTimeout bounds the start of a fix, sudo's checks of the
	// password among it, not its run.
	fixStartTimeout = 30 * time.Second
	// fixCallTimeout bounds a call to the member a fix is for, which starts
	// it there (fixStartTimeout), or reads its latest run.
	fixCallTimeout = 45 * time.Second
)

// newFixRunner returns this node's runner of Doctor fixes, whose runs end
// once base does: Run's, as the daemon stops. A run's end wakes the Doctor
// (wakeDoctor).
//
// Nothing waits for a run that base ends to stop: its commands get SIGTERM,
// and then SIGKILL, from the run's own goroutine, while the daemon goes on
// stopping, and may exit before they end. Under systemd that leaves none
// running: the service's stop kills every process of its control group, the
// commands of a fix among them.
func (c *Core) newFixRunner(base context.Context) *fixrun.Runner {
	return fixrun.New(base, fixrun.Config{
		Account:     c.cfg.FixAccount,
		Timeout:     fixTimeout,
		OutputLimit: fixOutputLimit,
		Done:        c.wakeDoctor,
		Log:         c.cfg.Log,
		Clock:       c.cfg.Clock,
	})
}

// fixRunner returns this node's runner of Doctor fixes. Only Run's calls and
// tasks use it, so a Core that has not run is a programming error, and
// fixRunner panics.
func (c *Core) fixRunner() *fixrun.Runner {
	r := c.fixes.Load()
	if r == nil {
		panic("daemon: a Doctor fix was asked for before Run made this node's runner of fixes")
	}
	return r
}

// RunFix has member id run the fix of its check named check, with password
// for sudo, for caller, the address of the public API's caller (api.Node):
// this node's runner, if id is this node, and otherwise the member's, over
// PeerService. A member that is not connected is Unavailable, saying it is
// offline; the member's error is returned with its code and message.
func (c *Core) RunFix(ctx context.Context, id uuid.UUID, check, password, caller string) (outcome pb.FixOutcome, account string, err error) {
	if id == c.id.ID {
		return c.startFix(ctx, check, password, caller)
	}
	client, err := c.connectedPeer(id)
	if err != nil {
		return 0, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, fixCallTimeout)
	defer cancel()
	resp, err := client.RunFix(transport.WithPeer(ctx, id), &pb.RunFixRequest{Check: check, Password: password, Caller: caller})
	if err != nil {
		return 0, "", peerError(err)
	}
	return resp.GetOutcome(), resp.GetAccount(), nil
}

// FixRun returns member id's latest run of a fix, nil if it has had none, as
// RunFix reaches the member.
func (c *Core) FixRun(ctx context.Context, id uuid.UUID) (*pb.FixRun, error) {
	if id == c.id.ID {
		return c.latestFix(), nil
	}
	client, err := c.connectedPeer(id)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, fixCallTimeout)
	defer cancel()
	resp, err := client.FixRun(transport.WithPeer(ctx, id), &pb.FixRunRequest{})
	if err != nil {
		return nil, peerError(err)
	}
	return resp.GetRun(), nil
}

// connectedPeer returns the PeerService client for member id, another node,
// if it is connected: if not, Unavailable, saying it is offline, by its name.
func (c *Core) connectedPeer(id uuid.UUID) (pbconnect.PeerServiceClient, error) {
	if !slices.ContainsFunc(c.table.Connected(), func(p membership.Peer) bool { return p.From == id }) {
		return nil, connect.NewError(connect.CodeUnavailable, c.nameOf(id)+" is offline")
	}
	addr, ok := c.addressOf(id)
	if !ok {
		return nil, fmt.Errorf("daemon: node %s is connected, and its address is not known", id)
	}
	return c.peerClient(addr), nil
}

// peerError is err, a member's answer to a call about its fixes, or the
// failure of the call, as this node answers with it: with its code and its
// message. A member's answer is its own, which a handler may not return as
// it is (connect.Error.IsRemote).
func peerError(err error) error {
	cerr, ok := errors.AsType[*connect.Error](err)
	if !ok {
		return err
	}
	return connect.NewError(cerr.Code(), cerr.Message()).WithCause(err)
}

// startFix starts the fix of this node's check named name, as the Doctor's
// latest run found it, with password for sudo, for caller, whom the log
// names (fixrun.Runner.Start). A check the Doctor did not find, and a fix
// the runner refuses, are FailedPrecondition, saying why. Any other failure,
// such as sudo's, is Internal, in sudo's own words, and logged. The account
// is set with PASSWORD_NEEDED and PASSWORD_REFUSED alone.
func (c *Core) startFix(ctx context.Context, name, password, caller string) (outcome pb.FixOutcome, account string, err error) {
	checks := c.latestChecks()
	i := slices.IndexFunc(checks, func(check doctor.Check) bool { return check.Name == name })
	if i < 0 {
		return 0, "", connect.Errorf(connect.CodeFailedPrecondition, "%s has no check named %s", c.nameOf(c.id.ID), name)
	}
	ctx, cancel := context.WithTimeout(ctx, fixStartTimeout)
	defer cancel()
	started, err := c.fixRunner().Start(ctx, checks[i], password, caller)
	switch {
	case errors.Is(err, fixrun.ErrRefused):
		return 0, "", connect.NewError(connect.CodeFailedPrecondition, err.Error())
	case err != nil:
		c.cfg.Log.Error("a Doctor fix could not start", "check", name, "caller", caller, "err", err)
		return 0, "", connect.Errorf(connect.CodeInternal, "%s could not start the fix of its %s check: %v", c.nameOf(c.id.ID), name, err)
	}
	switch started {
	case fixrun.Started:
		return pb.FixOutcome_FIX_OUTCOME_STARTED, "", nil
	case fixrun.PasswordNeeded:
		return pb.FixOutcome_FIX_OUTCOME_PASSWORD_NEEDED, c.cfg.FixAccount.Name, nil
	case fixrun.PasswordRefused:
		return pb.FixOutcome_FIX_OUTCOME_PASSWORD_REFUSED, c.cfg.FixAccount.Name, nil
	case fixrun.Busy:
		return pb.FixOutcome_FIX_OUTCOME_BUSY, "", nil
	}
	panic(fmt.Sprintf("daemon: fixrun.Runner.Start returned the outcome %v, which RunFix has no answer for", started))
}

// latestFix returns this node's latest run of a fix, nil if it has had none
// since Run started.
func (c *Core) latestFix() *pb.FixRun {
	run, ok := c.fixRunner().Latest()
	if !ok {
		return nil
	}
	resp := &pb.FixRun{
		Check:     run.Check,
		Commands:  run.Commands,
		Started:   timestamppb.New(run.Started),
		ExitCode:  int32(run.ExitCode),
		Error:     run.Err,
		Output:    run.Output,
		Truncated: run.Truncated,
	}
	if !run.Ended.IsZero() {
		resp.Ended = timestamppb.New(run.Ended)
	}
	return resp
}

// fixService is PeerService's RunFix and FixRun, as every member serves them
// to the node that holds a store, which serves the public API's (RunFix):
// for this node's own fixes alone.
type fixService struct{ c *Core }

// RunFix starts the fix of this node's check that the request names
// (startFix), for the public API's caller, whom the log names with the
// node the call came through.
func (f fixService) RunFix(ctx context.Context, req *pb.RunFixRequest) (*pb.RunFixResponse, error) {
	from, err := fixCaller(ctx, "RunFix")
	if err != nil {
		return nil, err
	}
	if req.GetCaller() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "daemon: RunFix names no caller: the public API's caller's address is required")
	}
	outcome, account, err := f.c.startFix(ctx, req.GetCheck(), req.GetPassword(), fmt.Sprintf("%s through node %s", req.GetCaller(), from))
	if err != nil {
		return nil, err
	}
	return &pb.RunFixResponse{Outcome: outcome, Account: account}, nil
}

// FixRun returns this node's latest run of a fix (latestFix).
func (f fixService) FixRun(ctx context.Context, _ *pb.FixRunRequest) (*pb.FixRunResponse, error) {
	if _, err := fixCaller(ctx, "FixRun"); err != nil {
		return nil, err
	}
	return &pb.FixRunResponse{Run: f.c.latestFix()}, nil
}

// fixCaller returns the node that made call, whose context ctx is. A call
// with no calling node is a programming error: the service is not behind
// transport.RequireNode.
func fixCaller(ctx context.Context, call string) (uuid.UUID, error) {
	from, ok := transport.NodeFromContext(ctx)
	if !ok {
		return uuid.Nil, connect.NewError(connect.CodeInternal, "daemon: "+call+" names no calling node: PeerService must be served behind transport.RequireNode")
	}
	return from, nil
}
