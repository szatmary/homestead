package placement

import (
	"fmt"
	"slices"

	"github.com/szatmary/homestead/internal/quadlet"
	"github.com/szatmary/homestead/internal/registry"
	"github.com/szatmary/homestead/internal/workload"
)

// whyNotEligible says why a container cannot run on a node at all, or ""
// when it can. When several reasons apply the first of these wins, so the
// page shows one reason per node: not in the node list, not Linux, no
// matching platform, a device not here, port clash, a device another
// container uses (spec §5.2, §5.3), its copies of the container's Synced
// folders (copyProblem). used holds each device of one use that an earlier
// container holds, by share.
func whyNotEligible(n Node, c Container, claims portClaims, used map[string]string) string {
	if why := whyCannotRun(n, c); why != "" {
		return why
	}
	if port, owner, ok := claims.clash(n.ID, c.Ports); ok {
		return portReason(port, owner)
	}
	for _, d := range c.Devices {
		if owner, ok := used[d.Share]; ok && !d.Many {
			return fmt.Sprintf("%s is used by %s", d.Share, owner)
		}
	}
	return copyProblem(n.ID, c)
}

// whyCannotRun is the part of whyNotEligible that does not depend on where
// other containers are placed: the node list, Linux, the image's platforms,
// and each device in turn, which waits or is on another node. It is "" when
// the container could run on the node.
func whyCannotRun(n Node, c Container) string {
	if len(c.Placement.Nodes) > 0 && !slices.Contains(c.Placement.Nodes, n.ID) {
		return "not in this container's node list"
	}
	if n.OS != "linux" {
		return "can't run here: " + workload.LinuxOnly
	}
	if !runsOn(c, n) {
		return fmt.Sprintf("can't run here: the image has no %s/%s build", n.OS, n.Arch)
	}
	for _, d := range c.Devices {
		switch {
		case d.Waiting != "":
			return d.Waiting
		case n.ID != d.Node:
			return fmt.Sprintf("doesn't have the device %s", d.Share)
		}
	}
	return ""
}

// portReason is the sentence for a node where another container holds a
// host port this one wants.
func portReason(port, owner string) string {
	return fmt.Sprintf("port %s is used here by %s", port, owner)
}

// whyNotChosen says why an eligible node was passed over for a copy that
// still needs a place: a Doctor check blocks it, or it is offline. It is ""
// for a node that is neither.
func whyNotChosen(n Node) string {
	if n.Blocked != "" {
		return "blocked: " + n.Blocked
	}
	if !n.Connected {
		return "offline"
	}
	return ""
}

// runsOn reports whether one of the image's platforms has the node's OS and
// CPU type. The variant is not compared (spec §5.3).
func runsOn(c Container, n Node) bool {
	return slices.ContainsFunc(c.Platforms, func(p registry.Platform) bool { return p.OS == n.OS && p.Arch == n.Arch })
}

// portName is how a host port reads in a reason: "8080/tcp".
func portName(p quadlet.HostPort) string { return fmt.Sprintf("%d/%s", p.Port, p.Proto) }
