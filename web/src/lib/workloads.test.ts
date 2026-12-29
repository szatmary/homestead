import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  NetworkFolderSchema,
  ClusterCopyState,
  ImageChange_State,
  WorkloadFieldsSchema,
  WorkloadSchema,
  WorkloadsServiceWatchResponseSchema,
  WorkloadsViewSchema,
  type NetworkFolder,
  type Workload,
  type WorkloadsServiceWatchResponse,
} from "../gen/homestead/v1/public_pb";
import { Failover, WorkloadState } from "../gen/homestead/v1/records_pb";
import { Feed } from "../testing/feed";
import { fixtureTransport, LEADER_ID } from "../testing/fixtures";
import { container, NOT_READ, onNode } from "../testing/workloads";
import { createClients } from "./api";
import { RECONNECT_DELAY_MS } from "./watch";
import { WorkloadsStore } from "./workloads.svelte";

// A message whose view has a container running on one node for each name.
function message(...names: string[]): WorkloadsServiceWatchResponse {
  return messageOf(...names.map((name) => container(name, "busybox", [WorkloadState.RUNNING])));
}

function messageOf(...workloads: Workload[]): WorkloadsServiceWatchResponse {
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
  const hello = (more: MessageInitShape<typeof WorkloadSchema>): Workload =>
    container("hello", "busybox", [WorkloadState.RUNNING], more);
  const breaks: [string, Workload[], string][] = [
    ["a container with no fields", [hello({ fields: undefined })], "it left the fields of hello unset"],
    [
      "an UNSPECIFIED failover",
      [hello({ fields: create(WorkloadFieldsSchema, { image: "busybox", allNodes: true }) })],
      "the failover of hello is UNSPECIFIED",
    ],
    [
      "no copies, and not all nodes",
      [hello({ fields: create(WorkloadFieldsSchema, { image: "busybox", failover: Failover.MOVE }) })],
      "hello runs no copies and is not on all nodes",
    ],
    [
      "an UNSPECIFIED state",
      [hello({ nodes: [onNode(1, WorkloadState.UNSPECIFIED)] })],
      "the state of hello on node id-1 is UNSPECIFIED",
    ],
    ["two containers of one name", [hello({}), hello({})], "Watch sent two containers called hello"],
    [
      "two rows for one node",
      [hello({ nodes: [onNode(1, WorkloadState.RUNNING), onNode(1, WorkloadState.FAILED)] })],
      "hello has two rows for node id-1",
    ],
    [
      "an UNSPECIFIED state of an image check",
      [hello({ imageCheck: { container: "hello", image: "busybox" } })],
      "the state of hello's image check is UNSPECIFIED",
    ],
    [
      "an UNSPECIFIED state of an image change",
      [hello({ imageChange: { state: ImageChange_State.UNSPECIFIED } })],
      "the state of hello's image change is UNSPECIFIED",
    ],
    [
      "an UNSPECIFIED state of a copy of a Cluster folder",
      [hello({ clusterCopies: [{ nodeId: "id-1", nodeName: "node-1", folder: "/data" }] })],
      "the state of hello's copy of /data on node id-1 is UNSPECIFIED",
    ],
    [
      "two copies of one Cluster folder on one node",
      [
        hello({
          clusterCopies: [
            { nodeId: "id-1", nodeName: "node-1", folder: "/data", state: ClusterCopyState.IN_SYNC },
            { nodeId: "id-1", nodeName: "node-1", folder: "/data", state: ClusterCopyState.BEHIND },
          ],
        }),
      ],
      "hello has two copies of /data on node id-1",
    ],
    [
      "a variable that names a secret and has a value",
      [
        hello({
          fields: create(WorkloadFieldsSchema, {
            image: "busybox",
            allNodes: true,
            failover: Failover.MOVE,
            environment: [{ key: "CLAIM_TOKEN", value: "claim-8d2f", secret: "hello/CLAIM_TOKEN" }],
          }),
        }),
      ],
      "the variable CLAIM_TOKEN of hello names a secret and has a value",
    ],
    [
      "rows before its image's platforms are read",
      [hello(NOT_READ)],
      "hello has rows, reasons, spares or platforms, but no list of its image's platforms has been read",
    ],
    [
      "reasons before its image's platforms are read",
      [
        container("hello", "busybox", [], {
          ...NOT_READ,
          unplaced: [{ nodeId: "id-1", nodeName: "node-1", reason: "offline" }],
        }),
      ],
      "hello has rows, reasons, spares or platforms, but no list of its image's platforms has been read",
    ],
    [
      "spares before its image's platforms are read",
      [container("hello", "busybox", [], { ...NOT_READ, spares: { nodes: [] } })],
      "hello has rows, reasons, spares or platforms, but no list of its image's platforms has been read",
    ],
    [
      "platforms before its image's platforms are read",
      [container("hello", "busybox", [], { platformsRead: undefined })],
      "hello has rows, reasons, spares or platforms, but no list of its image's platforms has been read",
    ],
  ];
  for (const [what, workloads, why] of breaks) {
    it(`is broken by ${what}, which ends the stream and keeps the last good view`, async () => {
      vi.useFakeTimers();
      const h = started();
      await vi.advanceTimersByTimeAsync(0);
      feed(h, 0).push(message("whoami"));
      feed(h, 0).push(messageOf(...workloads));
      await vi.advanceTimersByTimeAsync(0);
      expect(h.store.error).toBe(`Live updates of containers stopped: The server broke the API's contract: ${why}.`);
      expect(feed(h, 0).aborted).toBe(true);
      expect(h.store.live).toBe(false);
      expect(h.store.view?.workloads.map((w) => w.name)).toEqual(["whoami"]);
    });
  }

  const networkFolder = (id: string, name: string) => create(NetworkFolderSchema, { id, name, nodeId: LEADER_ID, nodeName: "nuc-office", path: "/srv/media" });
  const networkFolderBreaks: [string, NetworkFolder[], string][] = [
    ["two network folders of one ID", [networkFolder("s1", "Media"), networkFolder("s1", "Photos")], "Watch sent two network folders with the ID s1"],
    ["two network folders of one name, in any case", [networkFolder("s1", "Media"), networkFolder("s2", "MEDIA")], "Watch sent two network folders called MEDIA"],
  ];
  for (const [what, networkFolders, why] of networkFolderBreaks) {
    it(`is broken by ${what}`, async () => {
      const h = started();
      await vi.waitFor(() => expect(h.feeds).toHaveLength(1));
      feed(h, 0).push(create(WorkloadsServiceWatchResponseSchema, { view: create(WorkloadsViewSchema, { networkFolders }) }));
      await vi.waitFor(() =>
        expect(h.store.error).toBe(`Live updates of containers stopped: The server broke the API's contract: ${why}.`),
      );
    });
  }

  it("holds the network folders", async () => {
    const h = started();
    await vi.waitFor(() => expect(h.feeds).toHaveLength(1));
    const networkFolders = [networkFolder("s1", "Media"), networkFolder("s2", "Photos")];
    feed(h, 0).push(create(WorkloadsServiceWatchResponseSchema, { view: create(WorkloadsViewSchema, { networkFolders }) }));
    await vi.waitFor(() => expect(h.store.live).toBe(true));
    expect(h.store.view?.networkFolders.map((s) => s.name)).toEqual(["Media", "Photos"]);
  });

  it("is kept by a container that sets a variable twice and publishes a host port twice", async () => {
    const h = started();
    await vi.waitFor(() => expect(h.feeds).toHaveLength(1));
    const fields = create(WorkloadFieldsSchema, {
      image: "busybox",
      allNodes: true, failover: Failover.MOVE,
      ports: [
        { host: 8080, container: 80, protocol: "tcp" },
        { host: 8080, container: 81, protocol: "tcp" },
      ],
      environment: [
        { key: "A", value: "1" },
        { key: "A", value: "2" },
      ],
    });
    feed(h, 0).push(messageOf(hello({ fields })));
    await vi.waitFor(() => expect(h.store.live).toBe(true));
    expect(h.store.view?.workloads[0]?.fields.environment).toHaveLength(2);
    expect(h.store.error).toBeUndefined();
  });

  it("is kept by a container whose image's platforms are not read yet, or could not be read, with no rows", async () => {
    const h = started();
    await vi.waitFor(() => expect(h.feeds).toHaveLength(1));
    const pending = container("hello", "busybox", [], NOT_READ);
    const failed = container("whoami", "busybox", [], {
      ...NOT_READ,
      platformsError: "can't read the image's platforms from docker.io: no such image",
    });
    feed(h, 0).push(messageOf(pending, failed));
    await vi.waitFor(() => expect(h.store.live).toBe(true));
    expect(h.store.view?.workloads.map((w) => w.name)).toEqual(["hello", "whoami"]);
    expect(h.store.error).toBeUndefined();
  });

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
