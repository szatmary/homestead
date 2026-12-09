package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/quadlet"
)

// The workload commands, which call WorkloadsService: workload add, workload
// list and workload remove. A workload is a container that every node with
// Podman runs.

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
		if _, err := r.workloads.Update(context.Background(), req); err != nil {
			return r.fail(err)
		}
		fmt.Fprintf(c.out, "Replaced container %s.\n", name)
		return nil
	}
	if _, err := r.workloads.Create(context.Background(), &pb.WorkloadsServiceCreateRequest{Name: name, Source: source}); err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Added container %s: one copy on every node with Podman.\n", name)
	return nil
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
		fmt.Fprintf(tw, "%s\t%s\t%s\n", w.GetName(), w.GetFields().GetImage(), nodesSummary(w.GetNodes()))
	}
	return tw.Flush()
}

// nodesSummary says how many of nodes run a container, and, for each that
// does not, its state and why.
func nodesSummary(nodes []*pb.WorkloadOnNode) string {
	running := 0
	var s strings.Builder
	for _, n := range nodes {
		if n.GetState() == pb.WorkloadState_WORKLOAD_STATE_RUNNING {
			running++
			continue
		}
		fmt.Fprintf(&s, "; %s: %s", n.GetNodeName(), plain(n.GetState()))
		if n.GetDetail() != "" {
			fmt.Fprintf(&s, " (%s)", n.GetDetail())
		}
	}
	return fmt.Sprintf("running on %d of %d nodes%s", running, len(nodes), s.String())
}

// removeWorkload is `homestead workload remove NAME`: every node stops and
// removes the container.
func (c *invocation) removeWorkload(args []string) error {
	name, err := c.parse("workload remove", args, Operand{Name: "NAME"}, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	if _, err := r.workloads.Remove(context.Background(), &pb.WorkloadsServiceRemoveRequest{Name: name}); err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Removed container %s.\n", name)
	return nil
}
