package cli

import (
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/szatmary/homestead/gen/homestead/v1"
	"github.com/szatmary/homestead/internal/transport"
)

// printStatus writes status, this node's as its daemon reports it, to w: its
// state, and for a member its role, its leader, the cluster's identity, its
// clock, which reads now, its peers, and every problem the daemon reports,
// then the browsers known to work with the web page (spec §10).
func printStatus(w io.Writer, now time.Time, status *pb.LocalServiceStatusResponse) error {
	switch status.GetState() {
	case pb.DaemonState_DAEMON_STATE_UNINITIALIZED:
		fmt.Fprintln(w, "This node is UNINITIALIZED: it is in no cluster. homestead init makes a new cluster, and homestead join joins one.")
	case pb.DaemonState_DAEMON_STATE_JOINING:
		fmt.Fprintln(w, "This node is JOINING: it has asked to join a cluster, and waits for the approval.")
	case pb.DaemonState_DAEMON_STATE_MEMBER:
		if err := printMember(w, now, status); err != nil {
			return err
		}
	default:
		return fmt.Errorf("the daemon reports the state %v, which local.proto never sends", status.GetState())
	}
	fmt.Fprintf(w, "Browsers known to work with the web page's post-quantum TLS: %s.\n", transport.SupportedBrowsers)
	return nil
}

// printMember writes the status of a member, whose clock reads now, to w.
func printMember(w io.Writer, now time.Time, status *pb.LocalServiceStatusResponse) error {
	names := map[string]string{status.GetNodeId(): status.GetName()}
	for _, p := range status.GetPeers() {
		names[p.GetId()] = p.GetName()
	}
	pairs, err := skewedPairNames(names, status.GetSkewedPairs())
	if err != nil {
		return err
	}
	role, err := roleName(status.GetRole())
	if err != nil {
		return err
	}

	fmt.Fprintf(w, "This node: %s (%s), a MEMBER\n", status.GetName(), status.GetNodeId())
	fmt.Fprintf(w, "Role: %s\n", role)
	if status.GetLeaderId() == "" {
		fmt.Fprintln(w, "Leader: none known")
	} else {
		fmt.Fprintf(w, "Leader: %s (%s)\n", status.GetLeaderName(), status.GetLeaderId())
	}
	fmt.Fprintf(w, "Cluster CA fingerprint: %s\n", status.GetCaFingerprint())
	if status.GetCertError() != "" {
		fmt.Fprintf(w, "Certificate: cannot be used now: %s\n", status.GetCertError())
	}
	if status.GetMissingDataKey() {
		fmt.Fprintln(w, "Data key: missing: this node can neither open secrets nor lead until the leader wraps the data key for it.")
	}
	if status.GetOwnRecordMissing() {
		fmt.Fprintln(w, "Member list: this node's own record is missing from it, so the node runs outside its cluster.")
	}
	// The peers' clocks are compared with this one (spec §12, "Clock skew").
	fmt.Fprintf(w, "This node's clock: %s\n", localTime(now))
	if len(status.GetPeers()) == 0 {
		fmt.Fprintln(w, "Peers: none")
	} else {
		fmt.Fprintln(w, "Peers:")
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "  NAME\tID\tCONNECTED\tREPORTED TIME")
		for _, p := range status.GetPeers() {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", p.GetName(), p.GetId(), yesNo(p.GetConnected()), reportedTime(p.GetReportedTime(), p.GetSkewed()))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	printSkewedPairs(w, pairs)
	return nil
}

// roleName is how status names role, a member's.
func roleName(role pb.NodeRole) (string, error) {
	switch role {
	case pb.NodeRole_NODE_ROLE_LEADER:
		return "leader", nil
	case pb.NodeRole_NODE_ROLE_RANKED:
		return "ranked: leader-eligible, holds the store, and may lead", nil
	case pb.NodeRole_NODE_ROLE_WORKER:
		return "worker: holds no store, and never leads", nil
	}
	return "", fmt.Errorf("the daemon reports a member's role as %v, which local.proto never sends", role)
}

// yesNo is b, as a table shows it.
func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// reportedTime is the wall-clock time a node reported, at, as a table shows
// it, with whether its clock is skewed: "-" when none has arrived.
func reportedTime(at *timestamppb.Timestamp, skewed bool) string {
	shown := "-"
	if at != nil {
		shown = localTime(at.AsTime())
	}
	if skewed {
		shown += " (skewed)"
	}
	return shown
}
