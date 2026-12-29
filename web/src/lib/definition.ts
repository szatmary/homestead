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

// What a copy does when its node goes away; empty for a container on every
// node, whose copies stay where they are.
export function nodeGoesAwayText(fields: WorkloadFields): string {
  if (fields.allNodes) return "";
  return `If its node goes away: ${fields.failover === Failover.STAY ? "wait for it" : "move to another node"}`;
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
