import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  WorkloadSchema,
  WorkloadsServiceWatchResponseSchema,
  WorkloadsViewSchema,
  type WorkloadsServiceWatchResponse,
} from "../gen/homestead/v1/public_pb";
import { Feed } from "../testing/feed";
import { fixtureTransport } from "../testing/fixtures";
import { createClients } from "./api";
import { RECONNECT_DELAY_MS } from "./watch";
import { WorkloadsStore } from "./workloads.svelte";

function message(...names: string[]): WorkloadsServiceWatchResponse {
  const workloads = names.map((name) => create(WorkloadSchema, { name }));
  return create(WorkloadsServiceWatchResponseSchema, { view: create(WorkloadsViewSchema, { workloads }) });
}

interface Harness {
  store: WorkloadsStore;
  feeds: Feed<WorkloadsServiceWatchResponse>[];
}

function harness(): Harness {
  const feeds: Feed<WorkloadsServiceWatchResponse>[] = [];
  const transport = fixtureTransport(undefined, {
    workloads: {
      async *watch(_req, ctx) {
        const feed = new Feed<WorkloadsServiceWatchResponse>();
        feeds.push(feed);
        yield* feed.serve(ctx.signal);
      },
    },
  });
  return { store: new WorkloadsStore(createClients(transport).workloads), feeds };
}

function feed(h: Harness, i: number): Feed<WorkloadsServiceWatchResponse> {
  const f = h.feeds[i];
  if (f === undefined) throw new Error(`no Watch call ${i} yet`);
  return f;
}

let running: WorkloadsStore | null = null;

function started(h: Harness = harness()): Harness {
  running = h.store;
  h.store.start();
  return h;
}

afterEach(() => {
  running?.stop();
  running = null;
  vi.useRealTimers();
});

describe("the view", () => {
  it("is unknown until the first message arrives, then holds it", async () => {
    const h = started();
    await vi.waitFor(() => expect(h.feeds).toHaveLength(1));
    expect(h.store.view).toBeUndefined();
    expect(h.store.live).toBe(false);
    feed(h, 0).push(message("hello"));
    await vi.waitFor(() => expect(h.store.live).toBe(true));
    expect(h.store.view?.workloads.map((w) => w.name)).toEqual(["hello"]);
    expect(h.store.error).toBeUndefined();
  });

  it("is replaced whole by each later message", async () => {
    const h = started();
    await vi.waitFor(() => expect(h.feeds).toHaveLength(1));
    feed(h, 0).push(message("hello"));
    feed(h, 0).push(message("hello", "whoami"));
    await vi.waitFor(() => expect(h.store.view?.workloads.map((w) => w.name)).toEqual(["hello", "whoami"]));
  });
});

describe("reconnecting", () => {
  it("watches again 2 s after the stream ends, and not before, keeping the last view", async () => {
    vi.useFakeTimers();
    const h = started();
    await vi.advanceTimersByTimeAsync(0);
    feed(h, 0).push(message("hello"));
    feed(h, 0).end();
    await vi.advanceTimersByTimeAsync(0);
    expect(h.store.live).toBe(false);
    expect(h.store.view?.workloads).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(RECONNECT_DELAY_MS - 1);
    expect(h.feeds).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(h.feeds).toHaveLength(2);
    feed(h, 1).push(message());
    await vi.advanceTimersByTimeAsync(0);
    expect(h.store.live).toBe(true);
    expect(h.store.view?.workloads).toHaveLength(0);
  });

  it("shows why a stream failed, and watches again 2 s later", async () => {
    vi.useFakeTimers();
    const h = started();
    await vi.advanceTimersByTimeAsync(0);
    feed(h, 0).push(message("hello"));
    feed(h, 0).fail(new ConnectError("the node is stopping", Code.Unknown));
    await vi.advanceTimersByTimeAsync(0);
    expect(h.store.error).toBe("Live updates of containers stopped: the node is stopping");
    await vi.advanceTimersByTimeAsync(RECONNECT_DELAY_MS);
    expect(h.feeds).toHaveLength(2);
    feed(h, 1).push(message("hello"));
    await vi.advanceTimersByTimeAsync(0);
    expect(h.store.error).toBeUndefined();
  });

  it("does not watch again after Unauthenticated, which needs a new login", async () => {
    vi.useFakeTimers();
    const h = started();
    await vi.advanceTimersByTimeAsync(0);
    feed(h, 0).fail(new ConnectError("no valid session", Code.Unauthenticated));
    await vi.advanceTimersByTimeAsync(0);
    expect(vi.getTimerCount()).toBe(0);
    await vi.advanceTimersByTimeAsync(10 * RECONNECT_DELAY_MS);
    expect(h.feeds).toHaveLength(1);
  });

  it("stop ends the stream and leaves no wait to reconnect", async () => {
    vi.useFakeTimers();
    const h = started();
    await vi.advanceTimersByTimeAsync(0);
    feed(h, 0).push(message("hello"));
    await vi.advanceTimersByTimeAsync(0);
    h.store.stop();
    await vi.advanceTimersByTimeAsync(0);
    expect(feed(h, 0).aborted).toBe(true);
    expect(h.store.live).toBe(false);
    expect(vi.getTimerCount()).toBe(0);
  });

  it("refuses a second start", () => {
    const h = started();
    expect(() => h.store.start()).toThrow("WorkloadsStore.start: the store is already watching");
  });
});

describe("the contract", () => {
  it("is broken by a message with no view", async () => {
    vi.useFakeTimers();
    const h = started();
    await vi.advanceTimersByTimeAsync(0);
    feed(h, 0).push(create(WorkloadsServiceWatchResponseSchema, {}));
    await vi.advanceTimersByTimeAsync(0);
    expect(h.store.error).toBe(
      "Live updates of containers stopped: The server broke the API's contract: it left the view in a Watch message unset.",
    );
    expect(feed(h, 0).aborted).toBe(true);
    await vi.advanceTimersByTimeAsync(RECONNECT_DELAY_MS);
    expect(h.feeds).toHaveLength(2);
  });
});
