// What the Overview shows: one line for each thing that needs the owner,
// each with a link to where it is seen or fixed, and the cluster's totals.
// The node list and its settings are the Nodes page's.

import { WorkloadState } from "../gen/homestead/v1/records_pb";
import { problemsOf } from "./doctor";
import { offline, usedPercent } from "./format";
import { nodeHref, workloadHref } from "./route";
import type { HeldNode } from "./state.svelte";
import { runningOn, runningWords } from "./workload";
import type { HeldWorkload } from "./workloads.svelte";

// One line: the node or container it is about, by name, then what is
// wrong.
export interface Attention {
  key: string;
  kind: "node" | "container";
  name: string;
  says: string;
  href: string;
}

// The lines for the APPROVED nodes, in their order, then for the
// containers, in theirs. A node's Doctor problems count only while it is
// connected: an offline node's results are stale, and its line says it is
// offline. A container gets one line, the most serious: failed, then can't
// run, then copies not running. A starting copy counts as running, so that
// a start does not flash a line. A container on every node wants a copy on
// each connected node it is assigned: an offline node's own line covers its
// copy.
//
// The header's health line (health.ts) is a count, not this list: it counts
// failed copies, and leaves can't-run to the Doctor problem behind it.
export function attention(approved: readonly HeldNode[], workloads: readonly HeldWorkload[]): Attention[] {
  const lines: Attention[] = [];
  for (const node of approved) {
    const line = (what: string, says: string, href: string): void => {
      lines.push({ key: `node ${node.id} ${what}`, kind: "node", name: node.name, says, href });
    };
    if (!node.connected) line("offline", `is ${offline(node.lastHeard).text}`, nodeHref(node.id));
    if (node.missingDataKey) line("data key", "is missing the data key", nodeHref(node.id));
    const problems = node.connected ? problemsOf(node).length : 0;
    if (problems > 0) line("doctor", `has ${problems} Doctor ${problems === 1 ? "problem" : "problems"}`, "#/doctor");
  }
  for (const w of workloads) {
    const says = containerTrouble(w);
    if (says !== null) {
      lines.push({ key: `container ${w.name}`, kind: "container", name: w.name, says, href: workloadHref(w.name) });
    }
  }
  return lines;
}

function containerTrouble(w: HeldWorkload): string | null {
  const on = (state: WorkloadState): string[] => w.nodes.filter((n) => n.state === state).map((n) => n.nodeName);
  const failed = on(WorkloadState.FAILED);
  if (failed.length > 0) return `failed on ${joined(failed)}`;
  const blocked = on(WorkloadState.BLOCKED);
  if (blocked.length > 0) return `can't run on ${joined(blocked)}`;
  const wanted = w.fields.allNodes ? w.nodes.length - on(WorkloadState.OFFLINE).length : w.fields.copies;
  if (runningOn(w) + on(WorkloadState.STARTING).length < wanted) return runningWords(w);
  return null;
}

// Names as a sentence lists them: "a", "a and b", "a, b and c".
function joined(names: readonly string[]): string {
  if (names.length <= 1) return names.join("");
  return `${names.slice(0, -1).join(", ")} and ${names.at(-1)}`;
}

export interface Totals {
  online: number;
  approved: number;
  // Across the connected nodes that report usage; null when none does.
  cpu: { percent: number; cores: number } | null;
  memory: { usedBytes: bigint; totalBytes: bigint } | null;
  fullestDisk: { node: string; mount: string; percent: number } | null;
  // One for each node whose GPU reports a reading, by node ID: names can
  // repeat.
  gpus: { id: string; node: string; percent: number }[];
}

// The cluster's figures, from the APPROVED nodes. CPU is weighted by each
// node's cores, so a busy Pi doesn't count as much as a busy PC.
export function totals(approved: readonly HeldNode[]): Totals {
  const reporting = approved.flatMap((node) =>
    node.connected && node.usage !== undefined ? [{ node, usage: node.usage }] : [],
  );
  let cores = 0;
  let busyCores = 0;
  let usedBytes = 0n;
  let totalBytes = 0n;
  let fullestDisk: Totals["fullestDisk"] = null;
  const gpus: Totals["gpus"] = [];
  for (const { node, usage } of reporting) {
    cores += node.facts.cores;
    busyCores += (usage.cpuPercent / 100) * node.facts.cores;
    usedBytes += usage.memUsedBytes;
    totalBytes += node.facts.memTotalBytes;
    for (const d of usage.disks) {
      const percent = usedPercent(d);
      if (percent !== null && (fullestDisk === null || percent > fullestDisk.percent)) {
        fullestDisk = { node: node.name, mount: d.mount, percent };
      }
    }
    if (usage.gpu.reading.case === "measured") gpus.push({ id: node.id, node: node.name, percent: usage.gpu.reading.value.percent });
  }
  const none = reporting.length === 0;
  return {
    online: approved.filter((n) => n.connected).length,
    approved: approved.length,
    cpu: none ? null : { percent: (busyCores / cores) * 100, cores },
    memory: none ? null : { usedBytes, totalBytes },
    fullestDisk,
    gpus,
  };
}
