// The one cluster status the header shows, computed from the Watch store's
// top-level values (public.proto, NodesService.Watch).

import type { Node, SkewedPair } from "../gen/homestead/v1/public_pb";
import { NodeState } from "../gen/homestead/v1/records_pb";

export interface ClusterView {
  readonly nodes: ReadonlyMap<string, Node>;
  readonly leaderId: string;
  readonly skewedPairs: readonly SkewedPair[];
  readonly missingDataKeyIds: readonly string[];
}

export interface Health {
  healthy: boolean;
  text: string;
}

function count(n: number, one: string, many: string): string {
  return `${n} ${n === 1 ? one : many}`;
}

// The cluster is healthy unless it has no leader, an APPROVED node that is
// not connected, a node missing the data key, or a skewed pair. Each cause
// has its own words; several are joined, the most serious first.
export function clusterHealth(view: ClusterView): Health {
  const problems: string[] = [];
  if (view.leaderId === "") problems.push("no leader");
  let offline = 0;
  for (const node of view.nodes.values()) {
    if (node.state === NodeState.APPROVED && !node.connected) offline++;
  }
  if (offline > 0) problems.push(`${count(offline, "node", "nodes")} offline`);
  if (view.missingDataKeyIds.length > 0) {
    problems.push(`${count(view.missingDataKeyIds.length, "node", "nodes")} missing the data key`);
  }
  if (view.skewedPairs.length > 0) {
    problems.push(`clocks skewed on ${count(view.skewedPairs.length, "pair", "pairs")} of nodes`);
  }
  if (problems.length === 0) return { healthy: true, text: "all healthy" };
  return { healthy: false, text: problems.join(" · ") };
}
