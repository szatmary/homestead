package cli

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
)

// gib is a gibibyte, the unit nodes shows memory in.
const gib = 1 << 30

// printNodes writes snapshot, the cluster's as NodesService.Watch sends it
// first, to w: a row for each node, with its state, role, priority and
// latest usage, and notes on what keeps it from its full standing; then the
// leader, and every skewed pair.
func printNodes(w io.Writer, snapshot *pb.ClusterSnapshot) error {
	names := map[string]string{}
	for _, n := range snapshot.GetNodes() {
		names[n.GetId()] = n.GetName()
	}
	leader := "none now: a call that changes the cluster fails until one leads"
	if id := snapshot.GetLeaderId(); id != "" {
		name, err := nameOf(names, id)
		if err != nil {
			return err
		}
		leader = name
	}
	pairs, err := skewedPairNames(names, snapshot.GetSkewedPairs())
	if err != nil {
		return err
	}

	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tID\tSTATE\tROLE\tPRIORITY\tCPU\tMEMORY\tGPU\tNOTES")
	for _, n := range snapshot.GetNodes() {
		role, err := roleOf(n)
		if err != nil {
			return err
		}
		cpu, mem, gpu, err := usageOf(n)
		if err != nil {
			return err
		}
		priority := "-"
		if n.GetState() == pb.NodeState_NODE_STATE_APPROVED {
			priority = priorityName(n.GetPriority())
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", n.GetName(), n.GetId(), stateName(n.GetState()), role, priority, cpu, mem, gpu, notesOf(n))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(w, "Leader: %s\n", leader)
	printSkewedPairs(w, pairs)
	return nil
}

// roleOf is n's role, by its standing (spec §12), as nodes shows it: "-"
// for a pending node, which has none yet; leader, eligible, probation or
// ranked for a leader-eligible node; and worker for any other, whatever else
// it reports.
func roleOf(n *pb.Node) (string, error) {
	switch n.GetState() {
	case pb.NodeState_NODE_STATE_PENDING:
		return "-", nil
	case pb.NodeState_NODE_STATE_APPROVED:
	default:
		return "", fmt.Errorf("the cluster lists node %s as %v, which public.proto never sends", n.GetId(), n.GetState())
	}
	switch {
	case n.GetLeader():
		return "leader", nil
	case !n.GetRanked():
		return "worker", nil
	case n.GetEligible():
		return "eligible", nil
	case n.GetInProbation():
		return "probation", nil
	}
	return "ranked", nil
}

// usageOf is n's latest usage, as nodes shows it: CPU, memory, and GPU; "-"
// for each when n has sent none, and "n/a" for a GPU that the node cannot
// read.
func usageOf(n *pb.Node) (cpu, mem, gpu string, err error) {
	u := n.GetUsage()
	if u == nil {
		return "-", "-", "-", nil
	}
	cpu = fmt.Sprintf("%.0f%%", u.GetCpuPercent())
	mem = fmt.Sprintf("%.1f/%.1f GiB", float64(u.GetMemUsedBytes())/gib, float64(n.GetFacts().GetMemTotalBytes())/gib)
	switch reading := u.GetGpu().GetReading().(type) {
	case *pb.GpuUsage_Unavailable:
		gpu = "n/a"
	case *pb.GpuUsage_Measured:
		gpu = fmt.Sprintf("%.0f%%", reading.Measured.GetPercent())
	default:
		return "", "", "", fmt.Errorf("the cluster reports node %s's usage with no GPU reading, which public.proto always sets", n.GetId())
	}
	return cpu, mem, gpu, nil
}

// notesOf is what nodes notes for n: for a pending node, what the Approve
// dialog shows; for an approved one, what keeps it from its full standing.
func notesOf(n *pb.Node) string {
	if n.GetState() == pb.NodeState_NODE_STATE_PENDING {
		return fmt.Sprintf("join code %s, suggested priority %s", n.GetJoinCode(), priorityName(n.GetDefaultPriority()))
	}
	var notes []string
	switch {
	case n.GetConnected():
	case n.GetLastHeard() != nil:
		notes = append(notes, "offline since "+localTime(n.GetLastHeard()))
	default:
		notes = append(notes, "offline")
	}
	if n.GetSkewed() {
		notes = append(notes, "skewed clock")
	}
	if n.GetMissingDataKey() {
		notes = append(notes, "missing the data key")
	}
	return strings.Join(notes, ", ")
}

// stateName is s, as the tool names a node's state: pending or approved.
func stateName(s pb.NodeState) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "NODE_STATE_"))
}
