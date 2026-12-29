package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"connectrpc.com/connect/v2"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/enumword"
)

// The node commands (spec §5), which call NodesService: nodes, node approve,
// node reject, node remove and node set.

// nodes is `homestead nodes`: it lists the cluster's nodes, as the first
// message of NodesService.Watch, the snapshot, shows them (nodelist.go): with
// the leader, and every skewed pair, which no other call reports.
func (c *invocation) nodes(args []string) (err error) {
	if _, err := c.parse("nodes", args, NoOperand, noFlags); err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	stream, err := r.nodes.Watch(context.Background(), &pb.NodesServiceWatchRequest{})
	if err != nil {
		return r.fail(err)
	}
	defer func() { err = errors.Join(err, stream.Close()) }()
	first, err := stream.Receive()
	if err != nil {
		return r.fail(err)
	}
	snapshot := first.GetSnapshot()
	if snapshot == nil {
		return fmt.Errorf("the cluster's first Watch message is not its snapshot: %v", first)
	}
	return printNodes(c.out, snapshot)
}

// nodeOperand is the operand of the node commands.
var nodeOperand = Operand{Name: "ID"}

// approveNode is `homestead node approve ID [--priority PRIORITY]`: it admits
// a pending node, with the priority given, or else the one its machine
// suggests (default_priority).
func (c *invocation) approveNode(args []string) error {
	var priority enumFlag[pb.Priority]
	id, err := c.parse("node approve", args, nodeOperand, func(flags *flag.FlagSet) {
		flags.Var(&priority, "priority", "the node's priority: prefer, normal, avoid or never")
	})
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	ctx := context.Background()
	got, err := r.nodes.Get(ctx, &pb.NodesServiceGetRequest{Id: id})
	if err != nil {
		return r.fail(err)
	}
	node := got.GetNode()
	if node.GetState() != pb.NodeState_NODE_STATE_PENDING {
		return fmt.Errorf("node %s, %q, is %s, not pending: only a pending node is approved", id, node.GetName(), enumword.Of(node.GetState()))
	}
	if !priority.set {
		priority.value = node.GetDefaultPriority()
	}
	if _, err := r.nodes.Approve(ctx, &pb.NodesServiceApproveRequest{Id: id, Priority: priority.value}); err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Approved node %s, %q, at priority %s.\n", id, node.GetName(), enumword.Of(priority.value))
	return nil
}

// rejectNode is `homestead node reject ID`: it refuses a pending node.
func (c *invocation) rejectNode(args []string) error {
	id, err := c.parse("node reject", args, nodeOperand, noFlags)
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	if _, err := r.nodes.Reject(context.Background(), &pb.NodesServiceRejectRequest{Id: id}); err != nil {
		return r.fail(err)
	}
	fmt.Fprintf(c.out, "Rejected node %s: its machine is told, and that node can never join.\n", id)
	return nil
}

// removeNode is `homestead node remove ID [--force]`: it takes a node out of
// the cluster for good; with --force, without first moving its containers
// with Cluster folders off it.
func (c *invocation) removeNode(args []string) error {
	var force bool
	id, err := c.parse("node remove", args, nodeOperand, func(flags *flag.FlagSet) {
		flags.BoolVar(&force, "force", false, "remove the node without first moving its containers with Cluster folders off it")
	})
	if err != nil {
		return err
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.nodes.Remove(context.Background(), &pb.NodesServiceRemoveRequest{Id: id, Force: force})
	if err != nil {
		return r.removeError(err)
	}
	if !resp.GetConfirmed() {
		fmt.Fprintf(c.out, "Node %s led the cluster. %s\n", id, unconfirmedHandoff)
		return nil
	}
	fmt.Fprintf(c.out, "Removed node %s.\n", id)
	return nil
}

// setNode is `homestead node set ID [--name NAME] [--priority PRIORITY]
// [--builds yes|no]`: it renames a node, changes its priority, or whether it
// builds images, or several of these, in one write.
func (c *invocation) setNode(args []string) error {
	var name string
	var named bool
	var priority enumFlag[pb.Priority]
	var builds *bool
	id, err := c.parse("node set", args, nodeOperand, func(flags *flag.FlagSet) {
		flags.Func("name", "the node's new display name", func(s string) error {
			name, named = s, true
			return nil
		})
		flags.Var(&priority, "priority", "the node's new priority: prefer, normal, avoid or never")
		flags.Func("builds", "whether the node builds images: yes or no", func(s string) error {
			if s != "yes" && s != "no" {
				return errors.New("yes or no")
			}
			builds = new(s == "yes")
			return nil
		})
	})
	if err != nil {
		return err
	}
	if !named && !priority.set && builds == nil {
		return usageError{errors.New("node set needs --name, --priority or --builds")}
	}
	req := &pb.NodesServiceUpdateRequest{Id: id, Builds: builds}
	if named {
		req.Name = &name
	}
	if priority.set {
		req.Priority = &priority.value
	}
	r, err := c.connect()
	if err != nil {
		return err
	}
	defer r.close()
	resp, err := r.nodes.Update(context.Background(), req)
	if err != nil {
		return r.handoffError(err)
	}
	if !resp.GetConfirmed() {
		fmt.Fprintf(c.out, "Node %s led the cluster, and is demoted. %s\n", id, unconfirmedHandoff)
		return nil
	}
	fmt.Fprintf(c.out, "Changed node %s.\n", id)
	return nil
}

// unconfirmedHandoff says what a Remove or Update that answered confirmed
// false means (public.proto).
const unconfirmedHandoff = "The change is written, but not yet confirmed by another leader-eligible node: the old leader keeps its store until one confirms it, and finishes on its own. There is no need to retry."

// handoffError is the error of an Update that the cluster refused, as the
// user is told it: Aborted, a hand-off that timed out, changed nothing, and
// may be retried (public.proto).
func (r *remoteCluster) handoffError(err error) error {
	if a, ok := answer(err); ok && a.Code() == connect.CodeAborted {
		return fmt.Errorf("the node led the cluster, and its hand-off to another leader-eligible node timed out, so nothing changed: you may retry (%s)", a.Message())
	}
	return r.fail(err)
}

// removeError is the error of a Remove that the cluster refused, as the user is
// told it: Aborted, the node isn't removed, either as a container with Cluster
// folders didn't move off it first (notMoved), which --force goes past, or as
// the hand-off of a leader timed out; either may be retried (public.proto).
// Neither is "nothing changed": other containers may have moved first.
func (r *remoteCluster) removeError(err error) error {
	a, ok := answer(err)
	switch {
	case !ok || a.Code() != connect.CodeAborted:
		return r.fail(err)
	case notMoved(a):
		return fmt.Errorf("not removed: %s. You may retry; homestead node remove --force removes the node without moving its containers with Cluster folders off it first, and loses what they wrote that no other copy took", a.Message())
	}
	return fmt.Errorf("the node led the cluster, and its hand-off to another leader-eligible node timed out, so it isn't removed: you may retry (%s)", a.Message())
}
