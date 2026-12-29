package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/enumword"
	"github.com/szatmary/homestead/internal/quadlet"
)

// The workload commands, which call WorkloadsService: workload add, file, list,
// remove, stop, start, restart, update and back. A workload is a container, which the
// cluster runs as a number of copies, or on every node that can run it.

// versionLine begins the first line that `workload file` prints, before the
// file: the version of the container that the file was read at.
const versionLine = "# homestead: version "

// workloadFile is `homestead workload file NAME`: it prints the container's
// file, under a line that names its version, for addWorkload to replace it at.
func (c *invocation) workloadFile(args []string) error {
	name, err := c.parse("workload file", args, Operand{Name: "NAME"}, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	w, err := r.workload(name)
	if err != nil {
		return err
	}
	if w == nil {
		return fmt.Errorf("no container is called %s", name)
	}
	fmt.Fprintf(c.out, "%s%s\n%s", versionLine, w.GetVersion(), w.GetFile())
	return nil
}

// workload returns the container called name as the cluster lists it; nil if
// there is none.
func (r *remoteCluster) workload(name string) (*pb.Workload, error) {
	resp, err := r.workloads.List(context.Background(), &pb.WorkloadsServiceListRequest{})
	if err != nil {
		return nil, r.fail(err)
	}
	return workloadIn(resp.GetView(), name), nil
}

// workloadIn returns the container called name in v; nil if there is none.
func workloadIn(v *pb.WorkloadsView, name string) *pb.Workload {
	for _, w := range v.GetWorkloads() {
		if w.GetName() == name {
			return w
		}
	}
	return nil
}

// takeVersion returns file without its first line, if that is the one
// workloadFile printed, and the version it names; "" if it isn't.
func takeVersion(file string) (version, rest string) {
	first, after, _ := strings.Cut(file, "\n")
	version, ok := strings.CutPrefix(strings.TrimSuffix(first, "\r"), versionLine)
	if !ok {
		return "", file
	}
	return version, after
}

// addWorkload is `homestead workload add FILE [--replace]`: it runs the
// container that the quadlet file FILE defines, whose name is the file's. A
// file that workloadFile printed replaces the container it is of, if that is
// still at the version it was read at, which the cluster checks. Any other
// replaces a container of its name only with --replace.
func (c *invocation) addWorkload(args []string) error {
	var replace bool
	path, err := c.parse("workload add", args, Operand{Name: "FILE"}, func(f *flag.FlagSet) {
		f.BoolVar(&replace, "replace", false, "replace a container of the same name")
	})
	if err != nil {
		return err
	}
	name, err := quadlet.NameFromFileName(filepath.Base(path))
	if err != nil {
		return err
	}
	read, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	version, file := takeVersion(string(read))
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	if version != "" {
		return c.replaceWorkload(r, name, version, file, 1)
	}
	now, err := r.workload(name)
	switch {
	case err != nil:
		return err
	case now == nil:
		resp, err := r.workloads.Create(context.Background(), &pb.WorkloadsServiceCreateRequest{Name: name, Source: fileSource(file)})
		if err != nil {
			return r.fail(err)
		}
		fmt.Fprintf(c.out, "Added container %s.\n", name)
		c.printIgnored(resp.GetIgnored(), 0)
		return nil
	case !replace:
		return fmt.Errorf(`a container called %s exists: use "homestead workload file %s", or --replace`, name, name)
	}
	return c.replaceWorkload(r, name, now.GetVersion(), file, 0)
}

func fileSource(file string) *pb.WorkloadSource {
	return &pb.WorkloadSource{Source: &pb.WorkloadSource_File{File: file}}
}

// replaceWorkload replaces the container called name with file, if it is
// still at version. taken is how many lines addWorkload took off the top of
// the user's file: the cluster counts the lines of what is left.
func (c *invocation) replaceWorkload(r *remoteCluster, name, version, file string, taken uint32) error {
	resp, err := r.workloads.Update(context.Background(), &pb.WorkloadsServiceUpdateRequest{Name: name, Version: version, Source: fileSource(file)})
	if a, ok := answer(err); ok && taken > 0 {
		switch a.Code() {
		case connect.CodeNotFound:
			return fmt.Errorf("%s: to add it, take out the file's first line, its version", a.Message())
		case connect.CodeInvalidArgument:
			return fmt.Errorf("%s\nLines are counted without the file's first, its version.", a.Message())
		}
	}
	if err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Replaced container %s.\n", name)
	c.printIgnored(resp.GetIgnored(), taken)
	return nil
}

// printIgnored prints a note for each line of the file that Homestead
// ignores, counted in the user's file, taken lines of whose top the cluster
// wasn't sent.
func (c *invocation) printIgnored(ignored []*pb.WorkloadProblem, taken uint32) {
	for _, p := range ignored {
		fmt.Fprintf(c.out, "line %d: %s\n", p.GetLine()+taken, p.GetMessage())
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

// updateWorkload is `homestead workload update NAME`: the container runs the
// image its file's tag names now.
func (c *invocation) updateWorkload(args []string) error {
	return c.changeImage("workload update", args, "Updated container %s.\n", func(r *remoteCluster, name string) (string, error) {
		resp, err := r.workloads.UpdateImage(context.Background(), &pb.WorkloadsServiceUpdateImageRequest{Name: name})
		return resp.GetImage(), err
	})
}

// takeBackWorkload is `homestead workload back NAME`: the container runs the
// image it ran before its last updateWorkload or takeBackWorkload.
func (c *invocation) takeBackWorkload(args []string) error {
	return c.changeImage("workload back", args, "Container %s is back on its previous image.\n", func(r *remoteCluster, name string) (string, error) {
		resp, err := r.workloads.GoBack(context.Background(), &pb.WorkloadsServiceGoBackRequest{Name: name})
		return resp.GetImage(), err
	})
}

// changeImage runs command, whose operand is a container's name: begin begins
// a change of the container's image, and returns the new one. It follows the
// change to its end, and then prints done, a format of the name.
func (c *invocation) changeImage(command string, args []string, done string, begin func(r *remoteCluster, name string) (image string, err error)) error {
	name, err := c.parse(command, args, Operand{Name: "NAME"}, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	image, err := begin(r, name)
	if err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Downloading %s\n", image)
	for {
		// A Watch may end at any time, as when another node leads: the next
		// begins with how things stand.
		changed, err := r.watchImage(command, name, image)
		if err != nil {
			return err
		}
		if changed {
			fmt.Fprintf(c.out, done, name)
			return nil
		}
	}
}

// watchImage watches the container called name until it runs image, which
// command began, and reports that it does; false if the Watch ended first. A
// change that failed, or was dropped, is an error.
func (r *remoteCluster) watchImage(command, name, image string) (changed bool, err error) {
	unknown := func(err error) error { return fmt.Errorf("how it ended isn't known: %w", r.fail(err)) }
	stream, err := r.workloads.Watch(context.Background(), &pb.WorkloadsServiceWatchRequest{})
	if err != nil {
		return false, unknown(err)
	}
	defer func() { err = errors.Join(err, stream.Close()) }()
	for {
		m, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, unknown(err)
		}
		w := workloadIn(m.GetView(), name)
		switch change := w.GetImageChange(); {
		case w == nil:
			return false, fmt.Errorf("%s was removed", name)
		case w.GetRunningImage() == image:
			return true, nil
		case change.GetState() == pb.ImageChange_STATE_FAILED:
			return false, fmt.Errorf("%s didn't change: %s", name, change.GetError())
		case change == nil:
			return false, fmt.Errorf(`%s didn't change: the cluster's leader did, which drops a download: run "homestead %s %s" again`, name, command, name)
		}
	}
}
