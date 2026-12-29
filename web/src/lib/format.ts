// How the page writes the API's values: sizes, percents, GPU readings,
// times, roles, priorities, devices' kinds, containers' states, marks in their
// logs, failover, images' platforms and problems, and nodes the page has no
// name for.

import { timestampDate, type Timestamp } from "@bufbuild/protobuf/wkt";
import {
  ClusterCopyState,
  TokenScope,
  type DiskMeasurement,
  type GpuUsage,
  type Node,
  type NodeDiskUsage,
  type NodeFacts,
  type WorkloadPlatform,
  type WorkloadProblem,
  type ZfsPool,
  RecipeBuild_State,
} from "../gen/homestead/v1/public_pb";
import { DeviceKind, DiskEncryption, LogMark, NodeState, Priority, WorkloadState } from "../gen/homestead/v1/records_pb";

const UNITS = ["B", "K", "M", "G", "T", "P", "E"] as const;

// A size in decimal units: one decimal place below 10 ("6.1G"), whole
// numbers from 10 ("16G"), and never a trailing ".0".
export function bytes(n: bigint): string {
  if (n < 0n) throw new RangeError(`bytes: a size cannot be negative, got ${n}`);
  let value = Number(n);
  let unit = 0;
  let text = sizeText(value, unit);
  while (Number(text) >= 1000 && unit < UNITS.length - 1) {
    value /= 1000;
    unit++;
    text = sizeText(value, unit);
  }
  return `${text}${UNITS[unit]}`;
}

// A file's size, as bytes writes it, with the unit spelled out: "5 B",
// "1.2 KB".
export function fileSize(n: number): string {
  const size = bytes(BigInt(n));
  const unit = size.slice(-1);
  return `${size.slice(0, -1)} ${unit === "B" ? unit : `${unit}B`}`;
}

function sizeText(value: number, unit: number): string {
  if (unit === 0 || value >= 10) return Math.round(value).toString();
  return value.toFixed(1).replace(/\.0$/, "");
}

export function percent(n: number): string {
  return `${Math.round(n)}%`;
}

// How full the node's fullest disk is: the one disk figure a row has room
// for, and the one that explains a problem. A dash when no disk the sample
// read has a size.
export function fullestDisk(disks: readonly NodeDiskUsage[]): string {
  const fullest = fullestOf(disks);
  return fullest === null ? "—" : percent(fullest.percent);
}

// The fullest of disks, and how full it is, 0 to 100; null when the sample
// read a size for none of them.
export function fullestOf(disks: readonly NodeDiskUsage[]): { mount: string; percent: number } | null {
  let fullest: { mount: string; percent: number } | null = null;
  for (const d of disks) {
    const used = usedPercent(d);
    if (used !== null && (fullest === null || used > fullest.percent)) fullest = { mount: d.mount, percent: used };
  }
  return fullest;
}

// How full one disk is, 0 to 100; null when the sample could not read it,
// or read no size.
function usedPercent(u: NodeDiskUsage): number | null {
  const m = diskReading(u);
  if (m === null || m.totalBytes === 0n) return null;
  return (Number(m.usedBytes) / Number(m.totalBytes)) * 100;
}

// The space in use on one disk, of its size; a dash when the sample could
// not read it.
export function diskUsage(u: NodeDiskUsage): string {
  const m = diskReading(u);
  return m === null ? "—" : `${bytes(m.usedBytes)} of ${bytes(m.totalBytes)}`;
}

// A ZFS pool's space in use, of its raw size, and its health unless all is
// well. A pool without figures, as one that is faulted, shows its health
// alone.
export function poolUsage(p: ZfsPool): string {
  if (p.allocatedBytes === undefined || p.sizeBytes === undefined) return p.health;
  const used = `${bytes(p.allocatedBytes)} of ${bytes(p.sizeBytes)}`;
  return p.health === "ONLINE" ? used : `${p.health}: ${used}`;
}

// A temperature, in whole degrees.
export function celsius(degrees: number): string {
  return `${Math.round(degrees)} °C`;
}

// What the sample read of a disk; null when it could not read it.
function diskReading(u: NodeDiskUsage): DiskMeasurement | null {
  switch (u.reading.case) {
    case "unavailable":
      return null;
    case "measured":
      return u.reading.value;
    case undefined:
      throw new Error("disk: a disk usage with no reading; the API always sets one");
  }
}

export function gpu(u: GpuUsage): string {
  switch (u.reading.case) {
    case "unavailable":
      return "—";
    case "measured":
      return percent(u.reading.value.percent);
    case undefined:
      throw new Error("gpu: a GPU usage with no reading; the API always sets one");
  }
}

function twoDigits(n: number): string {
  return n.toString().padStart(2, "0");
}

// The local time of day, as HH:MM.
export function clockTime(t: Timestamp): string {
  const d = timestampDate(t);
  return `${twoDigits(d.getHours())}:${twoDigits(d.getMinutes())}`;
}

// The local time of day, as HH:MM:SS.
export function clockSeconds(t: Timestamp): string {
  return `${clockTime(t)}:${twoDigits(timestampDate(t).getSeconds())}`;
}

// The local date, as YYYY-MM-DD.
export function calendarDate(t: Timestamp): string {
  const d = timestampDate(t);
  return `${d.getFullYear()}-${twoDigits(d.getMonth() + 1)}-${twoDigits(d.getDate())}`;
}

// The local date and time, as YYYY-MM-DD HH:MM.
export function dateTime(t: Timestamp): string {
  return `${calendarDate(t)} ${clockTime(t)}`;
}

// How long a container has been up, from when it started by the node's
// clock: "40 s", "12 min", "3 h 12 min". A start ahead of now, by clocks
// that differ, reads as 0 s.
export function upFor(since: Timestamp, now: Date): string {
  const seconds = Math.max(0, Math.floor((now.getTime() - timestampDate(since).getTime()) / 1000));
  if (seconds < 60) return `${seconds} s`;
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return `${minutes} min`;
  const hours = Math.floor(minutes / 60);
  const rest = minutes % 60;
  return rest === 0 ? `${hours} h` : `${hours} h ${rest} min`;
}

// The whole seconds from now until t, rounded up, and 0 once t has passed.
export function secondsUntil(t: Timestamp, now: Date): number {
  return Math.max(0, Math.ceil((timestampDate(t).getTime() - now.getTime()) / 1000));
}

// A container's state on a node, in plain words.
export function workloadStateName(state: WorkloadState): string {
  switch (state) {
    case WorkloadState.RUNNING:
      return "running";
    case WorkloadState.STARTING:
      return "starting";
    case WorkloadState.STOPPED:
      return "stopped";
    case WorkloadState.FAILED:
      return "failed";
    case WorkloadState.BLOCKED:
      return "blocked";
    case WorkloadState.NO_REPORT:
      return "no report";
    case WorkloadState.OFFLINE:
      return "offline";
    case WorkloadState.UNSPECIFIED:
      throw new Error("workloadStateName: UNSPECIFIED; the API always sets a state");
  }
}

// What happened between two lines of a container's logs, in a few words.
export function logMarkName(mark: LogMark): string {
  switch (mark) {
    case LogMark.RESTARTED:
      return "restarted";
    case LogMark.SKIPPED:
      return "lines skipped";
    case LogMark.SECRETS_UNKNOWN:
      return "secrets unknown";
    case LogMark.NODE_OFFLINE:
      return "node offline";
    case LogMark.UNSPECIFIED:
      throw new Error("logMarkName: UNSPECIFIED is a line, not a mark");
  }
}

// How a node's copy of a Cluster folder stands, in plain words.
export function clusterCopyStateName(state: ClusterCopyState): string {
  switch (state) {
    case ClusterCopyState.IN_SYNC:
      return "in sync";
    case ClusterCopyState.BEHIND:
      return "behind";
    case ClusterCopyState.CATCHING_UP:
      return "catching up";
    case ClusterCopyState.DOWN:
      return "down";
    case ClusterCopyState.NOT_SYNCED:
      return "not synced";
    case ClusterCopyState.UNSPECIFIED:
      throw new Error("clusterCopyStateName: UNSPECIFIED; the API always sets a state");
  }
}

// How a recipe's build stands, in a word.
export function buildStateName(state: RecipeBuild_State): string {
  switch (state) {
    case RecipeBuild_State.RUNNING:
      return "building";
    case RecipeBuild_State.BUILT:
      return "built";
    case RecipeBuild_State.FAILED:
      return "failed";
    case RecipeBuild_State.INTERRUPTED:
      return "interrupted";
    case RecipeBuild_State.UNSPECIFIED:
      throw new Error("buildStateName: UNSPECIFIED is not a state a build can be in");
  }
}

// What kind of device a node lists, in plain words.
export function deviceKindName(kind: DeviceKind): string {
  switch (kind) {
    case DeviceKind.USB:
      return "USB";
    case DeviceKind.SERIAL:
      return "serial port";
    case DeviceKind.GPIO:
      return "GPIO";
    case DeviceKind.I2C:
      return "I2C bus";
    case DeviceKind.SPI:
      return "SPI";
    case DeviceKind.VIDEO:
      return "video";
    case DeviceKind.SOUND:
      return "sound";
    case DeviceKind.GPU:
      return "GPU";
    case DeviceKind.ACCELERATOR:
      return "accelerator";
    case DeviceKind.TV_TUNER:
      return "TV tuner";
    case DeviceKind.OPTICAL:
      return "optical drive";
    case DeviceKind.KVM:
      return "KVM";
    case DeviceKind.DMA_HEAP:
      return "DMA heap";
    case DeviceKind.OTHER:
      return "other";
    case DeviceKind.UNSPECIFIED:
      throw new Error("deviceKindName: UNSPECIFIED; the API always sets a kind");
  }
}

// One of an image's platforms, as a registry writes it: "linux/arm64/v8".
export function platformText(p: WorkloadPlatform): string {
  return [p.os, p.arch, p.variant].filter((part) => part !== "").join("/");
}

// The start of a node's ID, for a node the page has no name for: its first 8
// hex digits.
function idStart(id: string): string {
  return `${id.slice(0, 8)}…`;
}

// How the page names a removed node, which has no name left (spec §5.5).
export function removedNode(id: string): string {
  return `removed node ${idStart(id)}`;
}

// How the page names a node it has no name for and does not know to be
// removed: by its ID alone, claiming nothing more.
export function unknownNode(id: string): string {
  return `node ${idStart(id)}`;
}

// One thing wrong with a definition, as the API's error messages write it:
// "line 7: ...", or the message alone for the file or fields as a whole.
export function problemText(problem: WorkloadProblem): string {
  return problem.line === 0 ? problem.message : `line ${problem.line}: ${problem.message}`;
}

// How the page says a node is offline: since when the node serving the page
// last heard from it, with the full date as a tooltip, or that it has not
// heard from it since it started (public.proto, Node.last_heard), with that
// as the tooltip.
export function offline(lastHeard: Timestamp | undefined): { text: string; title: string } {
  if (lastHeard === undefined) {
    return { text: "offline, not heard from yet", title: "not heard from since the node serving this page started" };
  }
  return { text: `offline since ${clockTime(lastHeard)}`, title: `last heard ${dateTime(lastHeard)}` };
}

// A pseudo-version that Go records for an untagged build: the commit's first
// 12 characters follow its 14-digit time, and +dirty marks uncommitted
// changes.
const PSEUDO_VERSION = /[-.]\d{14}-([0-9a-f]{12})(\+dirty)?$/;

// How the page shows a node's Homestead version (public.proto, Node.version):
// a pseudo-version as the commit's first 7 characters, keeping +dirty;
// any other as it is; with the whole version as a tooltip. An empty version
// is a node not heard from, or a daemon built before the field.
export function version(v: string): { text: string; title: string | undefined } {
  if (v === "") return { text: "version unknown", title: undefined };
  const pseudo = PSEUDO_VERSION.exec(v);
  if (pseudo === null) return { text: v, title: v };
  const [, commit = "", dirty = ""] = pseudo;
  return { text: `${commit.slice(0, 7)}${dirty}`, title: v };
}

// A node's machine in one line: system, architecture, cores and memory.
export function machine(facts: NodeFacts): string {
  const system = facts.osVersion === "" ? facts.os : `${facts.os} ${facts.osVersion}`;
  const cores = `${facts.cores} ${facts.cores === 1 ? "core" : "cores"}`;
  return `${system}, ${facts.arch}, ${cores}, ${bytes(facts.memTotalBytes)} memory`;
}

// An APPROVED node's role (spec §7.5): the leader; a node that stores the CA,
// which is any ranked node, in probation or offline; and a worker, which is
// not ranked.
export function role(node: Node): "leader" | "stores the CA" | "worker" {
  if (node.leader) return "leader";
  return node.ranked ? "stores the CA" : "worker";
}

// Whether a disk is encrypted, in words (spec §7.5). UNSPECIFIED is a node
// built before the field, which cannot tell. A value the page does not know
// is an error, never a guess.
export function diskWords(enc: DiskEncryption): "encrypted" | "not encrypted" | "can't tell" {
  switch (enc) {
    case DiskEncryption.ENCRYPTED:
      return "encrypted";
    case DiskEncryption.NOT_ENCRYPTED:
      return "not encrypted";
    case DiskEncryption.UNKNOWN:
    case DiskEncryption.UNSPECIFIED:
      return "can't tell";
    default:
      throw new Error(`diskWords: ${String(enc)} is not a disk encryption the page knows`);
  }
}

// A node's disk encryption in words, with why it can't tell as the tooltip
// (public.proto, Node.disk_encryption_reason), for where there is no room for
// the reason itself.
export function encryption(node: Node): { text: string; title: string | undefined } {
  return {
    text: diskWords(node.diskEncryption),
    title: node.diskEncryptionReason === "" ? undefined : node.diskEncryptionReason,
  };
}

// An approved node that stores the CA on a disk not known to be encrypted:
// the case the page warns of (spec §7.5). A disk it can't tell counts as not
// encrypted (spec §7.4).
export function caOnPlainDisk(node: Node): boolean {
  return (
    node.state === NodeState.APPROVED && node.priority !== Priority.NEVER && node.diskEncryption !== DiskEncryption.ENCRYPTED
  );
}

// The page's warnings, a few words each: each sits by what it is about.
// A node caOnPlainDisk is true for, under its Store CA box or its disk
// encryption.
export const CA_ON_PLAIN_DISK_WARNING = "CA key on an unencrypted disk";

// Why it matters, as that warning's tooltip.
export const CA_ON_PLAIN_DISK_DETAIL = "Anyone with physical access to this machine can access your Homestead network.";

// A node missing the data key (public.proto, Node.missing_data_key).
export const MISSING_DATA_KEY_WARNING = "No data key: can't open secrets or lead";

// How far apart two nodes' clocks may be before they share no records
// (membership.skewLimit), in words.
export const SKEW_LIMIT = "10 minutes";

// A node in a skewed pair (public.proto, Node.skewed).
export const SKEWED_WARNING = `Clock off by more than ${SKEW_LIMIT}`;

// The priorities a user can choose for a node that stores the CA, in rank
// order (spec §7.1). Never is the Store CA box off, not a choice here.
export const priorityChoices: readonly Priority[] = [Priority.PREFER, Priority.NORMAL, Priority.AVOID];

export function scopeName(scope: TokenScope): string {
  switch (scope) {
    case TokenScope.READ:
      return "read";
    case TokenScope.WRITE:
      return "write";
    case TokenScope.SHELL:
      return "shell";
    case TokenScope.UNSPECIFIED:
      throw new Error("scopeName: UNSPECIFIED is not a scope a token can have");
  }
}

// What a priority means (spec §12, "Rank").
export function priorityMeaning(p: Priority): string {
  switch (p) {
    case Priority.PREFER:
      return "Leader-eligible, and chosen to lead before normal and avoid nodes.";
    case Priority.NORMAL:
      return "Leader-eligible: holds the store, and may lead.";
    case Priority.AVOID:
      return "Leader-eligible, but leads only when no prefer or normal node can.";
    case Priority.NEVER:
      return "A worker: never holds the store, and never leads.";
    case Priority.UNSPECIFIED:
      throw new Error("priorityMeaning: UNSPECIFIED is not a priority a node can hold");
  }
}

export function priorityName(p: Priority): string {
  switch (p) {
    case Priority.PREFER:
      return "prefer";
    case Priority.NORMAL:
      return "normal";
    case Priority.AVOID:
      return "avoid";
    case Priority.NEVER:
      return "never";
    case Priority.UNSPECIFIED:
      throw new Error("priorityName: UNSPECIFIED is not a priority a node can hold");
  }
}

// The start of the digest that image, "<name>@sha256:<hex>", names: enough to
// tell two images apart.
export function shortDigest(image: string): string {
  const hex = /@[a-z0-9]+:([0-9a-f]{12})/.exec(image)?.[1];
  if (hex === undefined) throw new RangeError(`shortDigest: ${image} names no digest`);
  return hex;
}
