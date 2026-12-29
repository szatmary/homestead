// What a container's rows on the nodes and its node list add up to, for the
// Containers list, a container's page and its editor (spec §5.10), and which
// nodes can run it.

import type { Node, ClusterCopy, Workload, WorkloadFields, WorkloadOnNode } from "../gen/homestead/v1/public_pb";
import { Failover, WorkloadState } from "../gen/homestead/v1/records_pb";
import { CLUSTER, type FormFields } from "./draft.svelte";
import { removedNode, unknownNode, workloadStateName } from "./format";
import type { HeldNode } from "./state.svelte";
import type { HeldWorkload } from "./workloads.svelte";

// How many nodes run the container.
export function runningOn(w: Workload): number {
  return w.nodes.filter((on) => on.state === WorkloadState.RUNNING).length;
}

// How many copies the container should run: the copies of its fields, so
// that a copy no node took counts as missing; or, for one on every node, the
// nodes it is assigned.
function wanted(w: HeldWorkload): number {
  return w.fields.allNodes ? w.nodes.length : w.fields.copies;
}

// How many copies run, of those the container wants: "running 2 of 3
// copies", or, for one on every node, "running on 5 of 6 nodes"; or that the
// container is stopped, or stopping while a copy still runs.
export function runningWords(w: HeldWorkload): string {
  const running = runningOn(w);
  if (w.stopped) return running > 0 ? "stopping" : "stopped";
  const of = wanted(w);
  if (w.fields.allNodes) return `running on ${running} of ${of} ${of === 1 ? "node" : "nodes"}`;
  return `running ${running} of ${of} ${of === 1 ? "copy" : "copies"}`;
}

// Where a copy goes if its node goes down (spec §5.4), in a few words, for a
// number of copies while one runs: "if zone6 goes down: hub1, hub2", naming the
// node of a single copy, or "if a node goes down: …" for several. A copy that
// moves goes to one of the spares the leader recorded, or "nowhere to go"
// without one; a copy that waits "waits for it". Empty for a container on
// every node, which no copy leaves, for a stopped one, while no copy runs, and
// for a copy that moves while the leader has recorded no spares.
export function ifNodeGoesDown(w: HeldWorkload): string {
  if (w.fields.allNodes || w.stopped) return "";
  const [first] = w.nodes.filter((on) => on.state === WorkloadState.RUNNING);
  if (first === undefined) return "";
  const which = w.fields.copies === 1 ? first.nodeName : "a node";
  if (w.fields.failover === Failover.STAY) return `if ${which} goes down: waits for it`;
  if (w.spares === undefined) return "";
  const spares = w.spares.nodes.map((n) => n.nodeName);
  return `if ${which} goes down: ${spares.length === 0 ? "nowhere to go" : spares.join(", ")}`;
}

// The few words the page says a node can't run a container in, which the
// leader's reasons, shortened, and the node picker share: a node that is not
// Linux, and one without some of the devices the container uses.
const NEEDS_LINUX = "needs Linux";
function lacking(shares: readonly string[]): string {
  return `no ${shares.join(", ")}`;
}

// The leader's reason that a node does not run a container (internal/
// placement, whyNotEligible and whyNotChosen), in the page's few words where
// the leader's are long; any other as the leader gives it. The texts matched
// here are pinned by TestWhyCannotRunReasonsThePageShortens there.
export function shortReason(reason: string): string {
  // Another container of its group is the reason: "<name>: <reason>".
  const [, member, theirs] = /^([a-z0-9-]+): (.+)$/.exec(reason) ?? [];
  if (member !== undefined && theirs !== undefined) return `${member}: ${shortReason(theirs)}`;
  if (reason === "can't run here: containers run on Linux nodes only, for now") return NEEDS_LINUX;
  const device = /^doesn't have the device (.+)$/.exec(reason)?.[1];
  if (device !== undefined) return lacking([device]);
  const build = /^can't run here: the image has no (.+) build$/.exec(reason)?.[1];
  if (build !== undefined) return `no ${build} build`;
  return reason;
}

// Whether a device shared under share is plugged in on the node. A share
// whose device is unplugged, or whose node is gone, has a row with no device.
export function hasDevice(node: Pick<HeldNode, "devices">, share: string): boolean {
  return node.devices.some((d) => d.device !== undefined && d.share === share);
}

// Why the node can't run a container that uses devices, the shares named, in
// the page's few words; empty when it can. The node picker asks it of the
// facts the page holds: a node that is not Linux, and one without every
// device used plugged in. The leader's placement stays the authority, which
// also weighs the image's platforms, ports, and devices in use.
export function whyCannotRun(node: Pick<HeldNode, "facts" | "devices">, devices: readonly string[]): string {
  if (node.facts.os !== "linux") return NEEDS_LINUX;
  const missing = devices.filter((share) => !hasDevice(node, share));
  return missing.length === 0 ? "" : lacking(missing);
}

// Why a container can't have a Cluster folder as its fields stand, in the
// page's few words, as the server words it; empty when it can: it runs one
// copy. The folder's copies are kept on the store nodes, wherever the
// container runs.
export function whyNotCluster(fields: Pick<FormFields, "allNodes" | "copies">): string {
  return fields.allNodes || fields.copies !== 1 ? "Cluster needs one copy" : "";
}

// What the form says under its folders while one is Cluster and can't be
// kept as the fields stand (whyNotCluster); empty otherwise. The server's
// answer gives the same words as a problem of the fields, which the editor
// leaves to the form, so as not to say it twice.
export function clusterCannot(fields: Pick<FormFields, "allNodes" | "copies" | "folders">): string {
  return fields.folders.some((f) => f.keptOn === CLUSTER) ? whyNotCluster(fields) : "";
}

// One Cluster folder of a container, and each node's copy of it.
interface ClusterFolder {
  folder: string;
  copies: ClusterCopy[];
}

// A container's Cluster folders, each with its copies, in the order the view
// gives them: folder by folder, and for each, node by node.
export function clusterFolders(w: Workload): ClusterFolder[] {
  const groups = new Map<string, ClusterCopy[]>();
  for (const c of w.clusterCopies) {
    const copies = groups.get(c.folder);
    if (copies === undefined) groups.set(c.folder, [c]);
    else copies.push(c);
  }
  return [...groups].map(([folder, copies]) => ({ folder, copies }));
}

// Whether the leader has placed fewer copies of a container than it wants.
function isShort(w: HeldWorkload): boolean {
  return !w.stopped && !w.fields.allNodes && w.nodes.length < w.fields.copies;
}

// One reason no more of a container's copies are placed, and the names of
// the nodes it holds for.
interface ShortReason {
  reason: string;
  nodes: string[];
}

// Why no more of a container's copies are placed, while the leader has placed
// fewer than it wants: the leader's reasons for the nodes it does not run on,
// shortened, each once with its nodes, in the order the view gives the nodes.
// A node left out of the container's node list is no reason: the user chose
// that. None while every copy is placed, running or not, as the leader then
// gives reasons only for nodes that can't run it, and a placed copy that does
// not run has a row that says why; none for a container on every node, whose
// missing copies are on its rows too; and none for a stopped one.
export function whyShort(w: HeldWorkload): ShortReason[] {
  if (!isShort(w)) return [];
  const listed = w.fields.nodes;
  const groups = new Map<string, string[]>();
  for (const u of w.unplaced) {
    if (listed.length > 0 && !listed.includes(u.nodeId)) continue;
    const reason = shortReason(u.reason);
    const nodes = groups.get(reason);
    if (nodes === undefined) groups.set(reason, [u.nodeName]);
    else nodes.push(u.nodeName);
  }
  return [...groups].map(([reason, nodes]) => ({ reason, nodes }));
}

// The copy on the node waits for it, and Move can take it to another node
// (spec §5.4): the container has Failover=stay, and the node is not
// connected. A Failover=move copy moves on its own.
export function waitsForItsNode(fields: WorkloadFields, on: WorkloadOnNode): boolean {
  return !fields.allNodes && fields.failover === Failover.STAY && on.state === WorkloadState.OFFLINE;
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

// A host, and the containers on it.
interface Host {
  id: string;
  name: string;
  containers: { w: HeldWorkload; on: WorkloadOnNode }[];
}

// The hosts that containers are assigned to, by name, each with its
// containers, in the order given.
export function byHost(workloads: readonly HeldWorkload[]): Host[] {
  const hosts = new Map<string, Host>();
  for (const w of workloads) {
    for (const on of w.nodes) {
      let host = hosts.get(on.nodeId);
      if (host === undefined) {
        host = { id: on.nodeId, name: on.nodeName, containers: [] };
        hosts.set(on.nodeId, host);
      }
      host.containers.push({ w, on });
    }
  }
  return [...hosts.values()].sort((a, b) => a.name.localeCompare(b.name) || (a.id < b.id ? -1 : 1));
}

// The containers on no host, or short of a copy that no host takes.
export function notPlaced(workloads: readonly HeldWorkload[]): HeldWorkload[] {
  return workloads.filter((w) => w.nodes.length === 0 || isShort(w));
}

// How a container stands on one of its hosts, in a word: a stopped one is
// stopped there, whatever the host last said, or stopping while it runs.
export function stateWords(w: HeldWorkload, on: WorkloadOnNode): string {
  if (w.stopped) return on.state === WorkloadState.RUNNING ? "stopping" : "stopped";
  return workloadStateName(on.state);
}
