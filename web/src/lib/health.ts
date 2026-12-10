// The one cluster status the header shows, computed from the Watch store's
// top-level values (public.proto, NodesService.Watch).

import type { Node, SkewedPair } from "../gen/homestead/v1/public_pb";
import { NodeState, WorkloadState } from "../gen/homestead/v1/records_pb";
import { doctorTally } from "./doctor";
import type { HeldView } from "./workloads.svelte";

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
// not connected, a node missing the data key, a skewed pair, a Doctor
// problem on a connected node, or a container FAILED on a node. A BLOCKED
// container is not counted: its Doctor problem is. workloads is undefined
// until the first view arrives, which counts no container. Each cause has
// its own words; several are joined, the most serious first.
export function clusterHealth(view: ClusterView, workloads: HeldView | undefined): Health {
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
  const doctor = doctorTally(view.nodes.values()).problems;
  if (doctor > 0) problems.push(count(doctor, "Doctor problem", "Doctor problems"));
  const failed = workloads?.workloads.reduce(
    (n, w) => n + w.nodes.filter((on) => on.state === WorkloadState.FAILED).length,
    0,
  );
  if (failed !== undefined && failed > 0) problems.push(count(failed, "container failure", "container failures"));
  if (problems.length === 0) return { healthy: true, text: "all healthy" };
  return { healthy: false, text: problems.join(" · ") };
}
