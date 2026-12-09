// What a container's rows on the nodes add up to, for the Workloads list and
// a container's page (spec §6.8).

import type { Workload } from "../gen/homestead/v1/public_pb";
import { WorkloadState } from "../gen/homestead/v1/records_pb";

// How many nodes run the container.
export function runningOn(w: Workload): number {
  return w.nodes.filter((on) => on.state === WorkloadState.RUNNING).length;
}

// The short note after a container's row: how many nodes it failed on and
// how many it cannot run on ("1 failed, 2 can't run"); empty when neither.
export function trouble(w: Workload): string {
  const failed = w.nodes.filter((on) => on.state === WorkloadState.FAILED).length;
  const blocked = w.nodes.filter((on) => on.state === WorkloadState.BLOCKED).length;
  const parts: string[] = [];
  if (failed > 0) parts.push(`${failed} failed`);
  if (blocked > 0) parts.push(`${blocked} can't run`);
  return parts.join(", ");
}
