import { create } from "@bufbuild/protobuf";
import { timestampFromMs, timestampMs } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  MissingDataKeyChangeSchema,
  NodeSchema,
  NodesServiceHistoryResponseSchema,
  NodesServiceWatchResponseSchema,
  SkewChangeSchema,
  SkewedPairSchema,
  UsageChangeSchema,
  type NodeUsage,
  type NodesServiceHistoryResponse,
  type NodesServiceWatchResponse,
} from "../gen/homestead/v1/public_pb";
import {
  ELIGIBLE_ID,
  fixtureHistory,
  fixtureSnapshot,
  fixtureTransport,
  LEADER_ID,
  leaderNode,
  PENDING_ID,
  pendingNode,
  WORKER_ID,
} from "../testing/fixtures";
import { createClients } from "./api";
import { ClusterStore, HISTORY_SAMPLES, RECONNECT_DELAY_MS } from "./state.svelte";

type Event = NodesServiceWatchResponse["event"];

function message(event: Event): NodesServiceWatchResponse {
  return create(NodesServiceWatchResponseSchema, { event });
}

const snapshot = (): NodesServiceWatchResponse => message({ case: "snapshot", value: fixtureSnapshot() });

type FeedItem = { message: NodesServiceWatchResponse } | { end: true } | { error: unknown };

// One Watch stream, fed by the test.
class Feed {
  #items: FeedItem[] = [];
  #wake: (() => void) | null = null;
  aborted = false;

  push(m: NodesServiceWatchResponse): void {
    this.#put({ message: m });
  }
  end(): void {
    this.#put({ end: true });
  }
  fail(error: unknown): void {
    this.#put({ error });
  }
  #put(item: FeedItem): void {
    this.#items.push(item);
    this.#wake?.();
  }

  async *serve(signal: AbortSignal): AsyncGenerator<NodesServiceWatchResponse> {
    signal.addEventListener("abort", () => {
      this.aborted = true;
      this.#wake?.();
    });
    for (;;) {
      while (this.#items.length === 0) {
        if (signal.aborted) return;
        await new Promise<void>((resolve) => (this.#wake = resolve));
      }
      const item = this.#items.shift();
      if (item === undefined || "end" in item) return;
      if ("error" in item) throw item.error;
      yield item.message;
    }
  }
}

interface Harness {
  store: ClusterStore;
  feeds: Feed[];
}

function harness(history?: (id: string) => Promise<NodesServiceHistoryResponse>): Harness {
  const feeds: Feed[] = [];
  const transport = fixtureTransport(undefined, {
    nodes: {
      async *watch(_req, ctx) {
        const feed = new Feed();
        feeds.push(feed);
        yield* feed.serve(ctx.signal);
      },
      ...(history && { history: (req) => history(req.id) }),
    },
  });
  return { store: new ClusterStore(createClients(transport).nodes), feeds };
}

function feed(h: Harness, i: number): Feed {
  const f = h.feeds[i];
  if (f === undefined) throw new Error(`no Watch call ${i} yet`);
  return f;
}

let running: ClusterStore | null = null;

async function live(h: Harness = harness()): Promise<Harness> {
  running = h.store;
  h.store.start();
  await vi.waitFor(() => expect(h.feeds).toHaveLength(1));
  feed(h, 0).push(snapshot());
  await vi.waitFor(() => expect(h.store.loaded).toBe(true));
  return h;
}

afterEach(() => {
  running?.stop();
  running = null;
  vi.useRealTimers();
});

function lastLeaderSample(): NodeUsage {
  const last = fixtureHistory(LEADER_ID).at(-1);
  if (last === undefined) throw new Error("fixtures: the leader has no history");
  return last;
}

// When the leader's last fixture sample was taken.
function lastLeaderSampleMs(): number {
  const at = lastLeaderSample().at;
  if (at === undefined) throw new Error("fixtures: the leader's last sample has no time");
  return timestampMs(at);
}

function sampleAt(ms: number, cpuPercent: number): NodeUsage {
  return { ...lastLeaderSample(), at: timestampFromMs(ms), cpuPercent };
}

describe("the snapshot", () => {
  it("fills the store", async () => {
    const { store } = await live();
    expect([...store.nodes.keys()]).toEqual([PENDING_ID, LEADER_ID, WORKER_ID, ELIGIBLE_ID]);
    expect(store.leaderId).toBe(LEADER_ID);
    expect(store.skewedPairs).toEqual([]);
    expect(store.missingDataKeyIds).toEqual([ELIGIBLE_ID]);
    expect(store.live).toBe(true);
    expect(store.error).toBeNull();
  });

  it("orders the nodes by name, then id", async () => {
    const { store } = await live();
    expect(store.ordered.map((n) => n.name)).toEqual(["mac-studio", "nuc-office", "pi-attic", "pi-garage"]);
  });

  it("loads the usage history of each approved node, and of no pending one", async () => {
    const { store } = await live();
    await vi.waitFor(() => expect(store.history.get(LEADER_ID)).toHaveLength(HISTORY_SAMPLES));
    await vi.waitFor(() => expect(store.history.get(ELIGIBLE_ID)).toHaveLength(HISTORY_SAMPLES));
    await vi.waitFor(() => expect(store.history.get(WORKER_ID)).toHaveLength(HISTORY_SAMPLES));
    expect(store.history.has(PENDING_ID)).toBe(false);
  });
});

describe("reading the store", () => {
  it("named: returns a node a top-level value names", async () => {
    const { store } = await live();
    expect(store.named(LEADER_ID).name).toBe("nuc-office");
    expect(() => store.named("unknown")).toThrow("ClusterStore.named: the store holds no node unknown");
  });

  it("samplesOf: gives none until History answers, then its samples", async () => {
    const answer = (samples: NodeUsage[]) => create(NodesServiceHistoryResponseSchema, { samples });
    let release: (r: NodesServiceHistoryResponse) => void = () => {
      throw new Error("History for the leader was not called");
    };
    const h = harness((id) =>
      id === LEADER_ID ? new Promise((resolve) => (release = resolve)) : Promise.resolve(answer(fixtureHistory(id))),
    );
    await live(h);
    expect(h.store.samplesOf(LEADER_ID)).toEqual([]);
    release(answer(fixtureHistory(LEADER_ID)));
    await vi.waitFor(() => expect(h.store.samplesOf(LEADER_ID)).toHaveLength(HISTORY_SAMPLES));
  });
});

describe("each event", () => {
  it("node: replaces a node it holds", async () => {
    const h = await live();
    feed(h, 0).push(message({ case: "node", value: create(NodeSchema, { ...leaderNode(), name: "nuc-den" }) }));
    await vi.waitFor(() => expect(h.store.nodes.get(LEADER_ID)?.name).toBe("nuc-den"));
  });

  it("node: adds a new node", async () => {
    const h = await live();
    const id = "0d9e8f7a-6b5c-4d3e-9f1a-2b3c4d5e6f70";
    feed(h, 0).push(message({ case: "node", value: create(NodeSchema, { ...pendingNode(), id, name: "laptop" }) }));
    await vi.waitFor(() => expect(h.store.nodes.get(id)?.name).toBe("laptop"));
  });

  it("node_left_id: drops the node and its history", async () => {
    const h = await live();
    await vi.waitFor(() => expect(h.store.history.has(WORKER_ID)).toBe(true));
    feed(h, 0).push(message({ case: "nodeLeftId", value: WORKER_ID }));
    await vi.waitFor(() => expect(h.store.nodes.has(WORKER_ID)).toBe(false));
    expect(h.store.history.has(WORKER_ID)).toBe(false);
  });

  it("leader_id: sets the leader, or none", async () => {
    const h = await live();
    feed(h, 0).push(message({ case: "leaderId", value: ELIGIBLE_ID }));
    await vi.waitFor(() => expect(h.store.leaderId).toBe(ELIGIBLE_ID));
    feed(h, 0).push(message({ case: "leaderId", value: "" }));
    await vi.waitFor(() => expect(h.store.leaderId).toBe(""));
  });

  it("skew: replaces the skewed pairs", async () => {
    const h = await live();
    const pair = create(SkewedPairSchema, { nodeAId: LEADER_ID, nodeBId: ELIGIBLE_ID });
    feed(h, 0).push(message({ case: "skew", value: create(SkewChangeSchema, { pairs: [pair] }) }));
    await vi.waitFor(() => expect(h.store.skewedPairs).toEqual([pair]));
  });

  it("missing_data_key: replaces the nodes missing the data key", async () => {
    const h = await live();
    feed(h, 0).push(message({ case: "missingDataKey", value: create(MissingDataKeyChangeSchema, { nodeIds: [] }) }));
    await vi.waitFor(() => expect(h.store.missingDataKeyIds).toEqual([]));
  });

  it("usage: replaces the node's usage and reported time, and adds the sample to its history", async () => {
    const h = await live();
    await vi.waitFor(() => expect(h.store.history.get(LEADER_ID)).toHaveLength(HISTORY_SAMPLES));
    const lastMs = lastLeaderSampleMs();
    const next = sampleAt(lastMs + 5_000, 77);
    const reportedTime = timestampFromMs(lastMs + 5_000);
    feed(h, 0).push(
      message({ case: "usage", value: create(UsageChangeSchema, { nodeId: LEADER_ID, usage: next, reportedTime }) }),
    );
    await vi.waitFor(() => expect(h.store.nodes.get(LEADER_ID)?.usage?.cpuPercent).toBe(77));
    expect(h.store.nodes.get(LEADER_ID)?.reportedTime).toEqual(reportedTime);
    const history = h.store.history.get(LEADER_ID);
    expect(history).toHaveLength(HISTORY_SAMPLES);
    expect(history?.at(-1)?.cpuPercent).toBe(77);
  });
});

describe("history", () => {
  it("keeps samples that arrived while History was loading", async () => {
    const answer = (samples: NodeUsage[]) => create(NodesServiceHistoryResponseSchema, { samples });
    let release: (r: NodesServiceHistoryResponse) => void = () => {
      throw new Error("History for the leader was not called");
    };
    const h = harness((id) =>
      id === LEADER_ID
        ? new Promise((resolve) => (release = resolve))
        : Promise.resolve(answer(fixtureHistory(id))),
    );
    await live(h);
    feed(h, 0).push(
      message({
        case: "usage",
        value: create(UsageChangeSchema, { nodeId: LEADER_ID, usage: sampleAt(lastLeaderSampleMs() + 5_000, 61) }),
      }),
    );
    await vi.waitFor(() => expect(h.store.history.get(LEADER_ID)).toHaveLength(1));
    release(answer(fixtureHistory(LEADER_ID).slice(-3)));
    await vi.waitFor(() => expect(h.store.history.get(LEADER_ID)).toHaveLength(4));
    expect(h.store.history.get(LEADER_ID)?.map((s) => s.cpuPercent).at(-1)).toBe(61);
  });
});

describe("reconnecting", () => {
  it("watches again 2 s after the stream ends, and not before", async () => {
    vi.useFakeTimers();
    const h = harness();
    running = h.store;
    h.store.start();
    await vi.advanceTimersByTimeAsync(0);
    expect(h.feeds).toHaveLength(1);
    feed(h, 0).push(snapshot());
    feed(h, 0).end();
    await vi.advanceTimersByTimeAsync(0);
    expect(h.store.live).toBe(false);
    await vi.advanceTimersByTimeAsync(RECONNECT_DELAY_MS - 1);
    expect(h.feeds).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(h.feeds).toHaveLength(2);
    expect(RECONNECT_DELAY_MS).toBe(2_000);
  });

  it("starts over from the new snapshot", async () => {
    vi.useFakeTimers();
    const h = harness();
    running = h.store;
    h.store.start();
    await vi.advanceTimersByTimeAsync(0);
    feed(h, 0).push(snapshot());
    feed(h, 0).push(message({ case: "leaderId", value: "" }));
    feed(h, 0).end();
    await vi.advanceTimersByTimeAsync(RECONNECT_DELAY_MS);
    expect(h.store.leaderId).toBe("");
    feed(h, 1).push(snapshot());
    await vi.advanceTimersByTimeAsync(0);
    expect(h.store.leaderId).toBe(LEADER_ID);
    expect(h.store.live).toBe(true);
  });

  it("shows why a stream failed, and watches again 2 s later", async () => {
    vi.useFakeTimers();
    const h = harness();
    running = h.store;
    h.store.start();
    await vi.advanceTimersByTimeAsync(0);
    feed(h, 0).push(snapshot());
    feed(h, 0).fail(new ConnectError("the node is stopping", Code.Unknown));
    await vi.advanceTimersByTimeAsync(0);
    expect(h.store.error).toBe("Live updates stopped: the node is stopping");
    await vi.advanceTimersByTimeAsync(RECONNECT_DELAY_MS - 1);
    expect(h.feeds).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(h.feeds).toHaveLength(2);
    feed(h, 1).push(snapshot());
    await vi.advanceTimersByTimeAsync(0);
    expect(h.store.error).toBeNull();
  });

  it("does not watch again after Unauthenticated, which needs a new login", async () => {
    vi.useFakeTimers();
    const h = harness();
    running = h.store;
    h.store.start();
    await vi.advanceTimersByTimeAsync(0);
    feed(h, 0).fail(new ConnectError("no valid session", Code.Unauthenticated));
    await vi.advanceTimersByTimeAsync(0);
    expect(vi.getTimerCount()).toBe(0);
    await vi.advanceTimersByTimeAsync(10 * RECONNECT_DELAY_MS);
    expect(h.feeds).toHaveLength(1);
  });

  it("stop ends the stream and leaves no wait to reconnect", async () => {
    vi.useFakeTimers();
    const h = harness();
    h.store.start();
    await vi.advanceTimersByTimeAsync(0);
    feed(h, 0).push(snapshot());
    await vi.advanceTimersByTimeAsync(0);
    h.store.stop();
    await vi.advanceTimersByTimeAsync(0);
    expect(feed(h, 0).aborted).toBe(true);
    expect(h.store.live).toBe(false);
    expect(vi.getTimerCount()).toBe(0);
    await vi.advanceTimersByTimeAsync(10 * RECONNECT_DELAY_MS);
    expect(h.feeds).toHaveLength(1);
  });

  it("stop during the wait to reconnect ends the wait", async () => {
    vi.useFakeTimers();
    const h = harness();
    h.store.start();
    await vi.advanceTimersByTimeAsync(0);
    feed(h, 0).end();
    await vi.advanceTimersByTimeAsync(RECONNECT_DELAY_MS / 2);
    h.store.stop();
    await vi.advanceTimersByTimeAsync(0);
    expect(vi.getTimerCount()).toBe(0);
    await vi.advanceTimersByTimeAsync(10 * RECONNECT_DELAY_MS);
    expect(h.feeds).toHaveLength(1);
  });
});

describe("the contract", () => {
  async function broken(events: Event[], expected: string): Promise<void> {
    vi.useFakeTimers();
    const h = harness();
    running = h.store;
    h.store.start();
    await vi.advanceTimersByTimeAsync(0);
    for (const event of events) feed(h, 0).push(message(event));
    await vi.advanceTimersByTimeAsync(0);
    expect(h.store.error).toBe(`Live updates stopped: The server broke the API's contract: ${expected}.`);
    expect(feed(h, 0).aborted).toBe(true);
    await vi.advanceTimersByTimeAsync(RECONNECT_DELAY_MS);
    expect(h.feeds).toHaveLength(2);
  }

  it("is broken by a first message that is not a snapshot", async () => {
    await broken([{ case: "leaderId", value: LEADER_ID }], "Watch's first message was leaderId, not a snapshot");
  });

  it("is broken by a second snapshot", async () => {
    await broken(
      [
        { case: "snapshot", value: fixtureSnapshot() },
        { case: "snapshot", value: fixtureSnapshot() },
      ],
      "Watch sent a second snapshot",
    );
  });

  it("is broken by a top-level value naming a node it never sent", async () => {
    await broken(
      [
        { case: "snapshot", value: fixtureSnapshot() },
        { case: "leaderId", value: "00000000-0000-4000-8000-000000000000" },
      ],
      "the leader is 00000000-0000-4000-8000-000000000000, which is not a node Watch sent",
    );
  });

  it("is broken by a node that left while a top-level value still names it", async () => {
    await broken(
      [
        { case: "snapshot", value: fixtureSnapshot() },
        { case: "nodeLeftId", value: ELIGIBLE_ID },
      ],
      `the nodes missing the data key include ${ELIGIBLE_ID}, which is not a node Watch sent`,
    );
  });

  it("is broken by usage for a node it never sent", async () => {
    await broken(
      [
        { case: "snapshot", value: fixtureSnapshot() },
        {
          case: "usage",
          value: create(UsageChangeSchema, { nodeId: "unknown", usage: sampleAt(0, 1) }),
        },
      ],
      "Watch sent usage for unknown, which is not a node Watch sent",
    );
  });

  it("is broken by a node address that is not an https URL", async () => {
    await broken(
      [
        { case: "snapshot", value: fixtureSnapshot() },
        { case: "node", value: create(NodeSchema, { ...leaderNode(), address: "javascript:alert(1)" }) },
      ],
      `the address of node ${LEADER_ID} is not an https URL: javascript:alert(1)`,
    );
  });

  it("is broken by a pending node with no join code", async () => {
    await broken(
      [
        { case: "snapshot", value: fixtureSnapshot() },
        { case: "node", value: create(NodeSchema, { ...pendingNode(), joinCode: "" }) },
      ],
      `the pending node ${PENDING_ID} has no join code`,
    );
  });
});
