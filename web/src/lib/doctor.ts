// What the Doctor's checks add up to, for the Doctor tab, the Overview and
// the header's health line (spec §6.8).

import type { DoctorCheck, Node } from "../gen/homestead/v1/public_pb";
import { NodeState } from "../gen/homestead/v1/records_pb";

// The checks that are problems: a failure that is not a note. A note is
// information the user cannot act on, such as a node that is not Linux.
export function problemsOf(node: Pick<Node, "checks">): DoctorCheck[] {
  return node.checks.filter((c) => !c.ok && !c.note);
}

interface DoctorTally {
  problems: number;
  nodes: number;
}

// The problems on the APPROVED nodes that are connected. An offline node's
// last results are stale, and it is counted as offline already.
export function doctorTally(nodes: Iterable<Node>): DoctorTally {
  const tally = { problems: 0, nodes: 0 };
  for (const node of nodes) {
    if (node.state !== NodeState.APPROVED || !node.connected) continue;
    const found = problemsOf(node).length;
    tally.problems += found;
    if (found > 0) tally.nodes++;
  }
  return tally;
}

// The name of the Doctor's check of Podman (doctor.PodmanCheck).
const PODMAN = "Podman";

// What the page says of a node whose Podman doesn't work, where it greys
// out Store CA.
export const NEEDS_PODMAN = "needs Podman";

// Whether the node's Podman works, as its latest Podman check says: a node
// that stores the CA runs the services container with Podman, so only such
// a node may be turned on. A node that reports no Podman check counts as
// one whose Podman doesn't work, as it does for the cluster.
export function podmanWorks(node: Pick<Node, "checks">): boolean {
  return node.checks.some((c) => c.name === PODMAN && c.ok);
}
