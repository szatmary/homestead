// What a container's rows on the nodes and its node list add up to, for the
// Workloads list, a container's page and its editor (spec §5.10).

import type { Node, Workload, WorkloadFields, WorkloadOnNode } from "../gen/homestead/v1/public_pb";
import { Failover, WorkloadState } from "../gen/homestead/v1/records_pb";
import { removedNode, unknownNode } from "./format";
import type { HeldWorkload } from "./workloads.svelte";

// How many nodes run the container.
export function runningOn(w: Workload): number {
  return w.nodes.filter((on) => on.state === WorkloadState.RUNNING).length;
}

// How many copies run, of those the container wants: "running 2 of 3
// copies", counting the copies of its fields, so that a copy no node took
// counts as missing; or, for one on every node, "running on 5 of 6 nodes",
// counting the nodes it is assigned.
export function runningWords(w: HeldWorkload): string {
  const running = runningOn(w);
  if (w.fields.allNodes) {
    const nodes = w.nodes.length;
    return `running on ${running} of ${nodes} ${nodes === 1 ? "node" : "nodes"}`;
  }
  const copies = w.fields.copies;
  return `running ${running} of ${copies} ${copies === 1 ? "copy" : "copies"}`;
}

// The copy on the node waits for it, and Move can take it to another node
// (spec §5.4): the container has Failover=stay, and the node is not
// connected. A Failover=move copy moves on its own.
export function waitsForItsNode(fields: WorkloadFields, on: WorkloadOnNode): boolean {
  return !fields.allNodes && fields.failover === Failover.STAY && on.state === WorkloadState.OFFLINE;
}

// A container's node list, in its order, as the page can name it: an
// APPROVED node by its name, and any other ID as unnamedNode calls it.
export function listedNames(
  ids: readonly string[],
  approved: readonly Pick<Node, "id" | "name">[],
  removedNodes: readonly string[],
): string[] {
  return ids.map((id) => approved.find((n) => n.id === id)?.name ?? unnamedNode(id, removedNodes));
}

// The IDs of a container's node list that name none of the APPROVED nodes,
// in its order: the editor shows each checked, to be taken out.
export function listedUnnamed(ids: readonly string[], approved: readonly Pick<Node, "id">[]): string[] {
  return ids.filter((id) => !approved.some((n) => n.id === id));
}

// What the page calls an ID of a container's node list that names none of
// the APPROVED nodes it has. Where the leader found it removed (the
// container's removedNodes, spec §5.5), a removed node. Otherwise the page
// cannot tell what it names: a node approved since the node stream last
// spoke, a pending node or a mistyped ID typed on the File tab. So it gives
// the ID alone.
export function unnamedNode(id: string, removedNodes: readonly string[]): string {
  return removedNodes.includes(id) ? removedNode(id) : unknownNode(id);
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
