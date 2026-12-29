package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/enumword"
	"github.com/szatmary/homestead/internal/quadlet"
)

// The workload commands, which call WorkloadsService: workload add, list,
// remove, stop, start and restart. A workload is a container, which the
// cluster runs as a number of copies, or on every node that can run it.

// addWorkload is `homestead workload add FILE`: it runs the container that
// the quadlet file FILE defines, whose name is the file's, in place of a
// container of that name, if there is one. Whether one exists is read from the
// cluster's list; if the container changes between that and the update, the
// cluster refuses the update, and the user runs the command again.
func (c *invocation) addWorkload(args []string) error {
	path, err := c.parse("workload add", args, Operand{Name: "FILE"}, noFlags)
	if err != nil {
		return err
	}
	name, err := quadlet.NameFromFileName(filepath.Base(path))
	if err != nil {
		return err
	}
	file, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	source := &pb.WorkloadSource{Source: &pb.WorkloadSource_File{File: string(file)}}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	listed, err := r.workloads.List(context.Background(), &pb.WorkloadsServiceListRequest{})
	if err != nil {
		return r.fail(err)
	}
	for _, w := range listed.GetView().GetWorkloads() {
		if w.GetName() != name {
			continue
		}
		req := &pb.WorkloadsServiceUpdateRequest{Name: name, Version: w.GetVersion(), Source: source}
		resp, err := r.workloads.Update(context.Background(), req)
		if err != nil {
			return r.fail(err)
		}
		fmt.Fprintf(c.out, "Replaced container %s.\n", name)
		c.printIgnored(resp.GetIgnored())
		return nil
	}
	resp, err := r.workloads.Create(context.Background(), &pb.WorkloadsServiceCreateRequest{Name: name, Source: source})
	if err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Added container %s.\n", name)
	c.printIgnored(resp.GetIgnored())
	return nil
}

// printIgnored prints a note for each line of the file that Homestead
// ignores.
func (c *invocation) printIgnored(ignored []*pb.WorkloadProblem) {
	for _, p := range ignored {
		fmt.Fprintf(c.out, "line %d: %s\n", p.GetLine(), p.GetMessage())
	}
}

// listWorkloads is `homestead workload list`: a row for each container, with
// its image and how it runs on the nodes.
func (c *invocation) listWorkloads(args []string) error {
	if _, err := c.parse("workload list", args, NoOperand, noFlags); err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.workloads.List(context.Background(), &pb.WorkloadsServiceListRequest{})
	if err != nil {
		return r.fail(err)
	}
	workloads := resp.GetView().GetWorkloads()
	if len(workloads) == 0 {
		fmt.Fprintln(c.out, "No containers.")
		return nil
	}
	tw := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tIMAGE\tNODES")
	for _, w := range workloads {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", w.GetName(), w.GetFields().GetImage(), runningSummary(w))
	}
	return tw.Flush()
}

// runningSummary says how many copies of a container run: against the number
// it wants, or, for one on every node, against the nodes it is assigned;
// then, for each node whose copy does not run, its state and why. A stopped
// container is "stopped", or "stopping" while a copy still runs, and a copy
// that stopped is no news. It counts as the web page does
// (web/src/lib/workload.ts, runningWords).
func runningSummary(w *pb.Workload) string {
	running := 0
	var s strings.Builder
	for _, n := range w.GetNodes() {
		if n.GetState() == pb.WorkloadState_WORKLOAD_STATE_RUNNING {
			running++
			continue
		}
		if w.GetStopped() && n.GetState() == pb.WorkloadState_WORKLOAD_STATE_STOPPED {
			continue
		}
		fmt.Fprintf(&s, "; %s: %s", n.GetNodeName(), enumword.Plain(n.GetState()))
		if n.GetDetail() != "" {
			fmt.Fprintf(&s, " (%s)", n.GetDetail())
		}
	}
	switch {
	case w.GetStopped() && running > 0:
		return "stopping" + s.String()
	case w.GetStopped():
		return "stopped" + s.String()
	case w.GetFields().GetAllNodes():
		return fmt.Sprintf("running on %d of %s%s", running, counted(len(w.GetNodes()), "node", "nodes"), s.String())
	}
	return fmt.Sprintf("running %d of %s%s", running, counted(int(w.GetFields().GetCopies()), "copy", "copies"), s.String())
}

// counted is n and the noun: one, for 1, and many otherwise.
func counted(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// removeWorkload is `homestead workload remove NAME`: each node that runs a
// copy of the container stops and removes it.
func (c *invocation) removeWorkload(args []string) error {
	return c.onWorkload("workload remove", args, "Removed", func(r *remoteCluster, name string) error {
		_, err := r.workloads.Remove(context.Background(), &pb.WorkloadsServiceRemoveRequest{Name: name})
		return err
	})
}

// stopWorkload is `homestead workload stop NAME`: no node runs the container
// until startWorkload.
func (c *invocation) stopWorkload(args []string) error {
	return c.onWorkload("workload stop", args, "Stopped", func(r *remoteCluster, name string) error {
		_, err := r.workloads.Stop(context.Background(), &pb.WorkloadsServiceStopRequest{Name: name})
		return err
	})
}

// startWorkload is `homestead workload start NAME`, which undoes stopWorkload.
func (c *invocation) startWorkload(args []string) error {
	return c.onWorkload("workload start", args, "Started", func(r *remoteCluster, name string) error {
		_, err := r.workloads.Start(context.Background(), &pb.WorkloadsServiceStartRequest{Name: name})
		return err
	})
}

// restartWorkload is `homestead workload restart NAME`: each node that runs a
// copy of the container restarts it.
func (c *invocation) restartWorkload(args []string) error {
	return c.onWorkload("workload restart", args, "Restarted", func(r *remoteCluster, name string) error {
		_, err := r.workloads.Restart(context.Background(), &pb.WorkloadsServiceRestartRequest{Name: name})
		return err
	})
}

// onWorkload runs command, whose operand is a container's name, by call, and
// then says what it did to the container: done, as "Removed".
func (c *invocation) onWorkload(command string, args []string, done string, call func(r *remoteCluster, name string) error) error {
	name, err := c.parse(command, args, Operand{Name: "NAME"}, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	if err := call(r, name); err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "%s container %s.\n", done, name)
	return nil
}
