package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/printable"
)

// The update commands, which call UpdatesService: update, which starts an
// update of Homestead and follows it to its end, and update check, status and
// stop. How things stand, they say in the server's words.

// update is `homestead update [VERSION]`: it updates every machine to a
// release, by default the newest, and fails if the update stops. One that runs
// already is followed, unless a VERSION is given, which the server refuses.
func (c *invocation) update(args []string) error {
	version, err := c.parse("update", args, Operand{Name: "VERSION", Optional: true}, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	if version == "" {
		resp, err := r.updates.Status(context.Background(), &pb.UpdatesServiceStatusRequest{})
		if err != nil {
			return r.updateError(err)
		}
		if runs(resp.GetStatus()) {
			fmt.Fprintln(c.out, printable.Line(resp.GetStatus().GetSummary()))
			return c.followUpdate(r, resp.GetStatus())
		}
		if version, err = c.newestOffer(r); version == "" || err != nil {
			return err
		}
	}
	fmt.Fprintf(c.out, "Updating every machine to %s, one at a time. Containers keep running; each machine's daemon restarts.\n", printable.Line(version))
	if c.env.IsTerminal {
		if yes, err := c.ask("Update now?", "whether to update"); !yes || err != nil {
			return err
		}
	}
	resp, err := r.updates.Start(context.Background(), &pb.UpdatesServiceStartRequest{Version: version})
	if err != nil {
		return r.updateError(err)
	}
	return c.followUpdate(r, resp.GetStatus())
}

// newestOffer checks for the newest release, and returns the one that a Start
// would take. With none it says how things stand, and returns "": an error if
// there is a release, but it can't be started.
func (c *invocation) newestOffer(r *remoteCluster) (string, error) {
	resp, err := r.updates.Check(context.Background(), &pb.UpdatesServiceCheckRequest{})
	if err != nil {
		return "", r.updateError(err)
	}
	status := resp.GetStatus()
	switch {
	case status.GetBlocked() != "":
		return "", fmt.Errorf("%s. %s", standing(status), cantStart(status))
	case status.GetOffer() == "" || wasStopped(status):
		fmt.Fprintln(c.out, standing(status))
	}
	return status.GetOffer(), nil
}

// runs reports whether an update runs.
func runs(status *pb.UpdateStatus) bool {
	return status.GetUpdate().GetState() == pb.UpdateState_UPDATE_STATE_RUNNING
}

// wasStopped reports whether the last update stopped before its end.
func wasStopped(status *pb.UpdateStatus) bool {
	return status.GetUpdate().GetState() == pb.UpdateState_UPDATE_STATE_STOPPED
}

// cantStart says why the update there is for the cluster can't be started.
func cantStart(status *pb.UpdateStatus) string {
	again := ""
	if wasStopped(status) {
		again = "again "
	}
	return "It can't be started " + again + "yet: " + printable.Line(status.GetBlocked())
}

// standing is what there is to say of status, on one line.
func standing(status *pb.UpdateStatus) string {
	switch {
	case status.GetSummary() != "":
		return printable.Line(status.GetSummary())
	case status.GetNewest() != "":
		return "Up to date."
	case status.GetCheckError() != "":
		return "The last check failed: " + printable.Line(status.GetCheckError())
	}
	return "No check yet: homestead update check looks for a newer release."
}

// checkUpdate is `homestead update check`.
func (c *invocation) checkUpdate(args []string) error {
	return c.showUpdate("update check", args, func(ctx context.Context, r *remoteCluster) (*pb.UpdateStatus, error) {
		resp, err := r.updates.Check(ctx, &pb.UpdatesServiceCheckRequest{})
		return resp.GetStatus(), err
	})
}

// updateStatus is `homestead update status`.
func (c *invocation) updateStatus(args []string) error {
	return c.showUpdate("update status", args, func(ctx context.Context, r *remoteCluster) (*pb.UpdateStatus, error) {
		resp, err := r.updates.Status(ctx, &pb.UpdatesServiceStatusRequest{})
		return resp.GetStatus(), err
	})
}

// stopUpdate is `homestead update stop`.
func (c *invocation) stopUpdate(args []string) error {
	return c.showUpdate("update stop", args, func(ctx context.Context, r *remoteCluster) (*pb.UpdateStatus, error) {
		resp, err := r.updates.Stop(ctx, &pb.UpdatesServiceStopRequest{})
		return resp.GetStatus(), err
	})
}

// showUpdate makes call, for command, and shows the status it answers: with a
// row for each machine, of an update that runs or was stopped.
func (c *invocation) showUpdate(command string, args []string, call func(context.Context, *remoteCluster) (*pb.UpdateStatus, error)) error {
	if _, err := c.parse(command, args, NoOperand, noFlags); err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	status, err := call(context.Background(), r)
	if err != nil {
		return r.updateError(err)
	}
	fmt.Fprintln(c.out, standing(status))
	switch {
	case status.GetBlocked() != "":
		fmt.Fprintln(c.out, cantStart(status))
	case status.GetOffer() != "" && !wasStopped(status):
		fmt.Fprintln(c.out, "homestead update installs it.")
	}
	if !runs(status) && !wasStopped(status) {
		return nil
	}
	tw := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NODE\tVERSION\tSTATE")
	for _, n := range status.GetUpdate().GetNodes() {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", printable.Line(n.GetName()), printable.Line(n.GetVersion()), printable.Line(n.GetSummary()))
	}
	return tw.Flush()
}

// updateError is r.fail(err), but for a node, or a leader, whose release has no
// UpdatesService.
func (r *remoteCluster) updateError(err error) error {
	if connect.CodeOf(err) == connect.CodeUnimplemented {
		return errors.New("the machine that answers, or the one that leads, runs a release that can't update itself yet: run the installer on every machine once")
	}
	return r.fail(err)
}

const (
	// updateAnswer bounds the wait for one answer of a cluster whose machines
	// restart.
	updateAnswer = 10 * time.Second
	// silenceSaid is how long the cluster may give no answer before it is
	// said: a machine that is updated restarts, and another may come to lead.
	silenceSaid = 2 * time.Minute
	// silenceEnds is when the command gives up: a machine has 10 minutes.
	silenceEnds = 15 * time.Minute
)

// followUpdate prints how the update of status goes, until it ends: with an
// error if it stops, or can't be followed. An interrupt ends the following
// alone.
func (c *invocation) followUpdate(r *remoteCluster, status *pb.UpdateStatus) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	started := status.GetUpdate().GetStarted().AsTime()
	said := map[string]string{} // what was last said of each machine, by its ID
	answered, lost := c.env.Now(), false
	for {
		if status != nil {
			answered, lost = c.env.Now(), false
			c.sayProgress(status.GetUpdate(), said)
			switch {
			case runs(status):
			case wasStopped(status):
				return errors.New(printable.Line(status.GetSummary()))
			default:
				if status.GetUpdate().GetDetail() == "" {
					fmt.Fprintf(c.out, "Every machine runs %s.\n", printable.Line(status.GetUpdate().GetVersion()))
				}
				if status.GetSummary() != "" { // which machines are off, or a later release
					fmt.Fprintln(c.out, printable.Line(status.GetSummary()))
				}
				return nil
			}
		}
		switch silence := c.env.Now().Sub(answered); {
		case silence >= silenceEnds:
			return fmt.Errorf("no answer from the cluster for %.0f minutes. The update may go on: homestead update status shows it", silenceEnds.Minutes())
		case silence >= silenceSaid && !lost:
			fmt.Fprintf(c.out, "No answer from the cluster for %.0f minutes: still trying\n", silenceSaid.Minutes())
			lost = true
		}
		c.pause(ctx, followPause)
		var err error
		status, err = r.updateSince(ctx, started)
		switch {
		case ctx.Err() != nil:
			return errors.New("no longer following. The update goes on: homestead update status shows it, homestead update stop stops it")
		case err != nil:
			return err
		}
	}
}

// updateSince asks for how the update that started then stands; nil for no
// answer, and for that of a leader that doesn't hold the update yet.
func (r *remoteCluster) updateSince(ctx context.Context, started time.Time) (*pb.UpdateStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, updateAnswer)
	defer cancel()
	resp, err := r.updates.Status(ctx, &pb.UpdatesServiceStatusRequest{})
	switch {
	case err != nil && unanswered(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("how it ended isn't known: %w", r.updateError(err))
	}
	status := resp.GetStatus()
	switch at := status.GetUpdate().GetStarted(); {
	case at == nil || at.AsTime().Before(started):
		return nil, nil
	case at.AsTime().After(started):
		return nil, errors.New("another update was started meanwhile: homestead update status shows it")
	}
	return status, nil
}

// sayProgress prints a line for each machine of update of which there is
// something new to say, since said, which it keeps: nothing of one that waits
// for its turn.
func (c *invocation) sayProgress(update *pb.Update, said map[string]string) {
	for _, n := range update.GetNodes() {
		if n.GetState() == pb.NodeUpdateState_NODE_UPDATE_STATE_WAITING || said[n.GetNodeId()] == n.GetSummary() {
			continue
		}
		said[n.GetNodeId()] = n.GetSummary()
		fmt.Fprintf(c.out, "%s: %s\n", printable.Line(n.GetName()), printable.Line(n.GetSummary()))
	}
}

// pause sleeps for d, or until ctx ends.
func (c *invocation) pause(ctx context.Context, d time.Duration) {
	slept := make(chan struct{})
	go func() {
		c.env.Sleep(d)
		close(slept)
	}()
	select {
	case <-slept:
	case <-ctx.Done():
	}
}
