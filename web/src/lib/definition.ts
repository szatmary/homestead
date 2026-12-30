// How a container's page writes the settings of its definition, and which
// containers use a secret (spec §6.8).

import type { WorkloadFields, WorkloadPort } from "../gen/homestead/v1/public_pb";
import { Failover } from "../gen/homestead/v1/records_pb";
import type { HeldWorkload } from "./workloads.svelte";

// The names of the settings, as the page lists them.
export const FIELD = {
  command: "Command",
  ports: "Ports",
  environment: "Environment",
  secretFiles: "Secret files",
  devices: "Devices",
  folders: "Folders",
  runsOn: "Runs on",
  group: "Group",
  logs: "Logs",
  other: "Other",
} as const;

// A published port, from the node's to the container's: "8080 → 80", and
// "53 → 53/udp" for a UDP one.
export function portText(p: WorkloadPort): string {
  return `${p.host} → ${p.container}${p.protocol === "udp" ? "/udp" : ""}`;
}

// How many copies run: "every node", "1 copy" or "2 copies".
export function copiesText(fields: WorkloadFields): string {
  if (fields.allNodes) return "every node";
  return `${fields.copies} ${fields.copies === 1 ? "copy" : "copies"}`;
}

// That a copy waits for its node when the node goes away; empty for one that
// moves, as copies do unless told otherwise, and for a container on every node.
export function nodeGoesAwayText(fields: WorkloadFields): string {
  return !fields.allNodes && fields.failover === Failover.STAY ? "waits for its node" : "";
}

// The names of the secrets a container's variables and files take their
// values from.
export function secretsOf(fields: WorkloadFields): string[] {
  const variables = fields.environment.map((e) => e.secret).filter((name) => name !== "");
  return [...variables, ...fields.secretFiles.map((f) => f.secret)];
}

// The containers that use the secret, in the order given.
export function secretUsers(workloads: readonly HeldWorkload[], secret: string): HeldWorkload[] {
  return workloads.filter((w) => secretsOf(w.fields).includes(secret));
}

// The container whose network w uses, as its file's Network=<name>.container
// says (internal/quadlet, placementReader.network); undefined for one with a
// network of its own.
function networkOf(w: HeldWorkload): string | undefined {
  const values = w.fileOnly.filter((s) => s.section === "Container" && s.key === "Network").map((s) => s.value);
  return values.find((value) => value.endsWith(".container"))?.slice(0, -".container".length);
}

// The containers that the nodes start again once those of changed get a
// secret's new value or another image, and that can't start while a value is
// missing, in the order of workloads: changed, and the containers on the
// network of one. None is stopped, nor on the network of a stopped one. A node
// starts no container on the network of one that itself uses another's, or
// that is not in its group (internal/workload, networkProblem).
export function startedWith(workloads: readonly HeldWorkload[], changed: readonly HeldWorkload[]): HeldWorkload[] {
  const starting = changed.filter((w) => !w.stopped);
  const owners = new Map(starting.filter((w) => networkOf(w) === undefined).map((w) => [w.name, w]));
  return workloads.filter((w) => {
    if (w.stopped) return false;
    if (starting.some((u) => u.name === w.name)) return true;
    const of = networkOf(w);
    return of !== undefined && owners.get(of)?.fields.group === w.fields.group;
  });
}
