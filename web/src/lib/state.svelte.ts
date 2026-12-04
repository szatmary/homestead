// The one store the Frame reads: the cluster's nodes and standing, kept
// current by NodesService.Watch, with each node's recent usage for its
// sparklines. It checks every message against public.proto's Watch contract,
// so the screens can rely on what it holds.

import { timestampMs, type Timestamp } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError, type Client } from "@connectrpc/connect";
import type {
  GpuUsage,
  Node,
  NodeFacts,
  NodesService,
  NodesServiceWatchResponse,
  NodeUsage,
  SkewedPair,
} from "../gen/homestead/v1/public_pb";
import { NodeState, Priority } from "../gen/homestead/v1/records_pb";
import { contractError, required } from "./api";
import { errorText } from "./outcomes";

export const RECONNECT_DELAY_MS = 2_000;

// One hour of samples, taken every 5 seconds: what History returns at most.
export const HISTORY_SAMPLES = 720;

// A usage sample with the fields the API always sets.
export type Usage = NodeUsage & { at: Timestamp; gpu: GpuUsage };

// A node as the store holds it: checked against the contract.
export type HeldNode = Node & { facts: NodeFacts; usage?: Usage };

const NO_SAMPLES: readonly Usage[] = [];

interface Standing {
  nodes: ReadonlyMap<string, HeldNode>;
  leaderId: string;
  skewedPairs: readonly SkewedPair[];
  missingDataKeyIds: readonly string[];
  history: ReadonlyMap<string, readonly Usage[]>;
}

export class ClusterStore {
  nodes = $state.raw<ReadonlyMap<string, HeldNode>>(new Map());
  leaderId = $state.raw("");
  skewedPairs = $state.raw<readonly SkewedPair[]>([]);
  missingDataKeyIds = $state.raw<readonly string[]>([]);
  // Each APPROVED node's samples, oldest first: History's answer, then the
  // usage events since.
  history = $state.raw<ReadonlyMap<string, readonly Usage[]>>(new Map());
  // A snapshot has arrived since start.
  loaded = $state.raw(false);
  // The stream is open and its snapshot has arrived.
  live = $state.raw(false);
  // Why the stream or a History call last failed; cleared by a new snapshot.
  error = $state.raw<string | null>(null);

  // Every node, by name, then id: the order of List and of the snapshot.
  ordered = $derived([...this.nodes.values()].sort(byNameThenId));

  readonly #client: Client<typeof NodesService>;
  #run: AbortController | null = null;

  constructor(client: Client<typeof NodesService>) {
    this.#client = client;
  }

  // Watches until stop, calling Watch again RECONNECT_DELAY_MS after each
  // stream ends or fails, except after Unauthenticated, which needs a login.
  start(): void {
    if (this.#run !== null) throw new Error("ClusterStore.start: the store is already watching");
    const run = new AbortController();
    this.#run = run;
    void this.#watchUntilStopped(run.signal);
  }

  // Ends the stream, any History call, and any wait to reconnect.
  stop(): void {
    this.#run?.abort();
    this.#run = null;
    this.live = false;
  }

  // A node that a top-level value names: leaderId, a skewed pair, or the
  // nodes missing the data key. The store holds every such node, since it
  // checks each message's references before keeping it.
  named(id: string): HeldNode {
    const node = this.nodes.get(id);
    if (node === undefined) throw new Error(`ClusterStore.named: the store holds no node ${id}`);
    return node;
  }

  // The node's samples, oldest first; none until History answers or its
  // first usage event arrives.
  samplesOf(id: string): readonly Usage[] {
    return this.history.get(id) ?? NO_SAMPLES;
  }

  async #watchUntilStopped(stopped: AbortSignal): Promise<void> {
    while (!stopped.aborted) {
      await this.#watchOnce(stopped);
      await delay(RECONNECT_DELAY_MS, stopped);
    }
  }

  async #watchOnce(stopped: AbortSignal): Promise<void> {
    const connection = new AbortController();
    const signal = AbortSignal.any([stopped, connection.signal]);
    try {
      let first = true;
      for await (const response of this.#client.watch({}, { signal })) {
        this.#apply(response, first, signal);
        first = false;
      }
    } catch (err) {
      if (stopped.aborted) return;
      if (ConnectError.from(err).code === Code.Unauthenticated) this.stop();
      this.error = `Live updates stopped: ${errorText(err)}`;
    } finally {
      // Ends the stream when a message broke the contract, and this
      // connection's History calls in every case.
      connection.abort();
      this.live = false;
    }
  }

  #apply(response: NodesServiceWatchResponse, first: boolean, signal: AbortSignal): void {
    const event = response.event;
    if (event.case === undefined) throw contractError("Watch sent a message with no event");
    if (first && event.case !== "snapshot") {
      throw contractError(`Watch's first message was ${event.case}, not a snapshot`);
    }
    if (!first && event.case === "snapshot") throw contractError("Watch sent a second snapshot");

    const next: Standing = {
      nodes: this.nodes,
      leaderId: this.leaderId,
      skewedPairs: this.skewedPairs,
      missingDataKeyIds: this.missingDataKeyIds,
      history: this.history,
    };
    switch (event.case) {
      case "snapshot": {
        const nodes = new Map(event.value.nodes.map((n) => [n.id, checkedNode(n)]));
        next.nodes = nodes;
        next.leaderId = event.value.leaderId;
        next.skewedPairs = event.value.skewedPairs;
        next.missingDataKeyIds = event.value.missingDataKeyIds;
        next.history = new Map([...this.history].filter(([id]) => nodes.has(id)));
        break;
      }
      case "node":
        next.nodes = new Map(this.nodes).set(event.value.id, checkedNode(event.value));
        break;
      case "nodeLeftId":
        if (!this.nodes.has(event.value)) throw contractError(`Watch said ${event.value} left, but never sent it`);
        next.nodes = without(this.nodes, event.value);
        next.history = without(this.history, event.value);
        break;
      case "leaderId":
        next.leaderId = event.value;
        break;
      case "skew":
        next.skewedPairs = event.value.pairs;
        break;
      case "missingDataKey":
        next.missingDataKeyIds = event.value.nodeIds;
        break;
      case "usage": {
        const { nodeId, reportedTime } = event.value;
        const node = this.nodes.get(nodeId);
        if (node === undefined) throw contractError(`Watch sent usage for ${nodeId}, which is not a node Watch sent`);
        const usage = checkedUsage(required(event.value.usage, `the usage in the usage event of ${nodeId}`), nodeId);
        next.nodes = new Map(this.nodes).set(nodeId, { ...node, usage, reportedTime });
        next.history = new Map(this.history).set(nodeId, latest([...(this.history.get(nodeId) ?? []), usage]));
        break;
      }
    }
    checkReferences(next);

    this.nodes = next.nodes;
    this.leaderId = next.leaderId;
    this.skewedPairs = next.skewedPairs;
    this.missingDataKeyIds = next.missingDataKeyIds;
    this.history = next.history;
    if (event.case === "snapshot") {
      this.loaded = true;
      this.live = true;
      this.error = null;
      for (const node of next.nodes.values()) {
        if (node.state === NodeState.APPROVED) void this.#loadHistory(node.id, signal);
      }
    }
  }

  async #loadHistory(id: string, signal: AbortSignal): Promise<void> {
    try {
      const { samples } = await this.#client.history({ id }, { signal });
      // A node that left meanwhile has no history to keep.
      if (signal.aborted || !this.nodes.has(id)) return;
      const loaded = samples.map((s) => checkedUsage(s, id));
      this.history = new Map(this.history).set(id, merged(loaded, this.history.get(id) ?? []));
    } catch (err) {
      if (signal.aborted) return;
      this.error = `Could not load the usage history of node ${id}: ${errorText(err)}`;
    }
  }
}

function byNameThenId(a: Node, b: Node): number {
  if (a.name !== b.name) return a.name < b.name ? -1 : 1;
  if (a.id !== b.id) return a.id < b.id ? -1 : 1;
  return 0;
}

function without<T>(map: ReadonlyMap<string, T>, id: string): ReadonlyMap<string, T> {
  const rest = new Map(map);
  rest.delete(id);
  return rest;
}

function latest(samples: readonly Usage[]): readonly Usage[] {
  return samples.slice(-HISTORY_SAMPLES);
}

// History's samples, then those that arrived by usage events after its last.
function merged(loaded: readonly Usage[], held: readonly Usage[]): readonly Usage[] {
  const last = loaded.at(-1);
  if (last === undefined) return held;
  const after = timestampMs(last.at);
  return latest([...loaded, ...held.filter((s) => timestampMs(s.at) > after)]);
}

// The node, checked against what public.proto promises of it.
export function checkedNode(node: Node): HeldNode {
  const facts = required(node.facts, `the facts of node ${node.id}`);
  // The page links to the address, so only an https URL may pass.
  if (node.address !== "" && !node.address.startsWith("https://")) {
    throw contractError(`the address of node ${node.id} is not an https URL: ${node.address}`);
  }
  switch (node.state) {
    case NodeState.PENDING:
      if (node.joinCode === "") throw contractError(`the pending node ${node.id} has no join code`);
      if (node.defaultPriority === Priority.UNSPECIFIED) {
        throw contractError(`the pending node ${node.id} has no default priority`);
      }
      break;
    case NodeState.APPROVED:
      if (node.priority === Priority.UNSPECIFIED) throw contractError(`the approved node ${node.id} has no priority`);
      break;
    default:
      throw contractError(`node ${node.id} is ${NodeState[node.state]}, not PENDING or APPROVED`);
  }
  const usage = node.usage === undefined ? undefined : checkedUsage(node.usage, node.id);
  return { ...node, facts, usage };
}

function checkedUsage(usage: NodeUsage, nodeId: string): Usage {
  const at = required(usage.at, `the time of a usage sample of node ${nodeId}`);
  const gpu = required(usage.gpu, `the GPU reading of a usage sample of node ${nodeId}`);
  return { ...usage, at, gpu };
}

// Every id a top-level value names is a node the stream already sent
// (public.proto, the order of Watch's events).
function checkReferences(s: Standing): void {
  const held = (id: string, what: string): void => {
    if (!s.nodes.has(id)) throw contractError(`${what} ${id}, which is not a node Watch sent`);
  };
  if (s.leaderId !== "") held(s.leaderId, "the leader is");
  for (const pair of s.skewedPairs) {
    held(pair.nodeAId, "a skewed pair names");
    held(pair.nodeBId, "a skewed pair names");
  }
  for (const id of s.missingDataKeyIds) held(id, "the nodes missing the data key include");
}

// Resolves after ms, or as soon as stopped is aborted, which it may already be.
function delay(ms: number, stopped: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    if (stopped.aborted) {
      resolve();
      return;
    }
    const cancel = (): void => {
      clearTimeout(timer);
      resolve();
    };
    const timer = setTimeout(() => {
      stopped.removeEventListener("abort", cancel);
      resolve();
    }, ms);
    stopped.addEventListener("abort", cancel, { once: true });
  });
}
