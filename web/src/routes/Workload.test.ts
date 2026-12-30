import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "../App.svelte";
import {
  ClusterCopyState,
  NetworkFolderSchema,
  type NodesServiceWatchResponse,
  NodesServiceWatchResponseSchema,
  type SecretsServiceSetRequest,
  type Workload,
  WorkloadFieldsSchema,
  WorkloadSchema,
  type WorkloadsServiceLogsResponse,
  WorkloadsServiceLogsResponseSchema,
  type WorkloadsServiceMoveRequest,
  type WorkloadsServiceWatchResponse,
  WorkloadsServiceWatchResponseSchema,
  type WorkloadsView,
  WorkloadsViewSchema,
} from "../gen/homestead/v1/public_pb";
import {
  Failover,
  ImageChange_State,
  ImageCheck_State,
  LogSource,
  WorkloadState,
} from "../gen/homestead/v1/records_pb";
import { createClients } from "../lib/api";
import { held, sentence } from "../testing/dialog";
import { Feed } from "../testing/feed";
import {
  ELIGIBLE_ID,
  fixtureSnapshot,
  LEADER_ID,
  fixtureTransport,
  REMOVED_ID,
  UNKNOWN_ID,
  viewThenHold,
  type FixtureOverrides,
} from "../testing/fixtures";
import { container, copiesOf, NOT_READ, onNode, secondsAgo, secondsAhead, viewOf } from "../testing/workloads";

const { RUNNING, FAILED, BLOCKED, STARTING, STOPPED, NO_REPORT, OFFLINE } = WorkloadState;

const IMAGE = "docker.io/traefik/whoami:v1.10";

// Shows the page at hash, with view as the first Watch message (none when
// undefined), and workloads and secrets answering the other calls. Returns
// the Watch feed, for later views.
function renderPage(
  view: WorkloadsView | undefined,
  hash = "#/containers/whoami",
  workloads: FixtureOverrides["workloads"] = {},
  secrets: FixtureOverrides["secrets"] = {},
): Feed<WorkloadsServiceWatchResponse> {
  location.hash = hash;
  const feed = new Feed<WorkloadsServiceWatchResponse>();
  if (view !== undefined) feed.push(watchMessage(view));
  const transport = fixtureTransport(undefined, {
    workloads: { watch: (_req, ctx) => feed.serve(ctx.signal), ...workloads },
    secrets,
  });
  render(App, { props: { clients: createClients(transport) } });
  return feed;
}

function watchMessage(view: WorkloadsView): WorkloadsServiceWatchResponse {
  return create(WorkloadsServiceWatchResponseSchema, { view });
}

function rowOf(node: string): HTMLElement {
  return within(screen.getByRole("table")).getByRole("row", { name: new RegExp(`^${node}\\b`) });
}

// The Settings list: the words of each row, by its name.
function settings(): Record<string, string[]> {
  const rows: Record<string, string[]> = {};
  let row: string[] = [];
  for (const el of document.querySelectorAll("dl > *")) {
    const words = el.textContent.trim().replace(/\s+/g, " ");
    if (el.tagName === "DT") rows[words] = row = [];
    else row.push(words);
  }
  return rows;
}

// Waits for every answer already given to reach the page: the fixture
// transport answers in promises alone, so one task is enough.
async function settled(): Promise<void> {
  await new Promise((resolve) => setTimeout(resolve, 0));
}

afterEach(() => {
  location.hash = "";
});

describe("Workload", () => {
  it("heads the page with the name, the image, and how many of the copies it wants run", async () => {
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING, RUNNING], { fields: copiesOf(IMAGE, 2) })));
    expect(await screen.findByRole("heading", { level: 1, name: "whoami" })).toBeTruthy();
    expect(screen.getAllByText(IMAGE).length).toBeGreaterThan(0);
    expect(screen.getByText("running 2 of 2 copies")).toBeTruthy();
  });

  it("shows the logs once Logs is pressed, and ends their call as they are closed", async () => {
    const logs = new Feed<WorkloadsServiceLogsResponse>();
    logs.push(create(WorkloadsServiceLogsResponseSchema, { lines: [{ source: LogSource.APP, text: "hello", nodeId: "id-1" }] }));
    let calls = 0;
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING])), undefined, {
      logs: (_req, ctx) => {
        calls++;
        return logs.serve(ctx.signal);
      },
    });
    const button = await screen.findByRole("button", { name: "Logs" });
    expect(calls).toBe(0);
    await fireEvent.click(button);
    expect(await screen.findByText("hello")).toBeTruthy();
    await fireEvent.click(screen.getByRole("button", { name: "Close" }));
    expect(screen.queryByRole("log")).toBeNull();
    await vi.waitFor(() => expect(logs.aborted).toBe(true));
    expect(calls).toBe(1);
  });

  it("has no Edit link, and no page under its own", async () => {
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING])));
    await screen.findByRole("table");
    expect(screen.queryByRole("link", { name: "Edit" })).toBeNull();
    location.hash = "#/containers/whoami/edit";
    expect(await screen.findByRole("heading", { level: 1, name: "No such page" })).toBeTruthy();
  });

  it("heads a container on every node with how many of its nodes run it", async () => {
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING, RUNNING, RUNNING, RUNNING, RUNNING, RUNNING])));
    expect(await screen.findByText("running on 6 of 6 nodes")).toBeTruthy();
  });

  it("has one row for each assigned node, in the assignment's order", async () => {
    const w = container("whoami", IMAGE, [], {
      fields: copiesOf(IMAGE, 2),
      nodes: [onNode(2, RUNNING), onNode(1, RUNNING)],
    });
    renderPage(viewOf(w));
    const table = await screen.findByRole("table");
    const [, ...rows] = within(table).getAllByRole("row");
    expect(rows.map((r) => within(r).getAllByRole("cell")[0]?.textContent)).toEqual(["node-2", "node-1"]);
  });

  describe("while fewer copies run than it should", () => {
    it("says after the count why no more run: the leader's reasons in a few words, each once with its nodes", async () => {
      const w = container("mediaserver", IMAGE, [], {
        fields: create(WorkloadFieldsSchema, {
          image: IMAGE,
          copies: 1,
          failover: Failover.MOVE,
          nodes: ["id-frame", "id-hub1", "id-hub2", "id-studio"],
        }),
        unplaced: [
          { nodeId: "id-frame", nodeName: "frame", reason: "can't run here: containers run on Linux nodes only, for now" },
          { nodeId: "id-hub1", nodeName: "hub1", reason: "doesn't have the device gpu" },
          { nodeId: "id-hub2", nodeName: "hub2", reason: "doesn't have the device gpu" },
          { nodeId: "id-hub6", nodeName: "hub6", reason: "not in this container's node list" },
          { nodeId: "id-studio", nodeName: "studio-b2", reason: "doesn't have the device gpu" },
        ],
      });
      renderPage(viewOf(w), "#/containers/mediaserver");
      await screen.findByRole("table");
      expect(screen.getByText(/^running /).textContent).toBe(
        "running 0 of 1 copy · needs Linux (frame); no gpu (hub1, hub2, studio-b2)",
      );
    });

    it("gives a reason it has no short words for as the leader does", async () => {
      const w = container("whoami", IMAGE, [], {
        fields: copiesOf(IMAGE, 2),
        nodes: [onNode(1, RUNNING)],
        unplaced: [{ nodeId: "id-3", nodeName: "hub3", reason: "offline" }],
      });
      renderPage(viewOf(w));
      await screen.findByRole("table");
      expect(screen.getByText(/^running /).textContent).toBe("running 1 of 2 copies · offline (hub3)");
    });
  });

  it("says nothing more than the count for a container on every node short of a copy", async () => {
    const w = container("whoami", IMAGE, [RUNNING, FAILED], {
      unplaced: [{ nodeId: "id-frame", nodeName: "frame", reason: "can't run here: containers run on Linux nodes only, for now" }],
    });
    renderPage(viewOf(w));
    await screen.findByRole("table");
    expect(screen.getByText(/^running /).textContent).toBe("running on 1 of 2 nodes");
  });

  it("says nothing more than the count while every copy is placed, though one is starting", async () => {
    const w = container("mediaserver", IMAGE, [STARTING], {
      fields: copiesOf(IMAGE, 1),
      unplaced: [
        { nodeId: "id-frame", nodeName: "frame", reason: "can't run here: containers run on Linux nodes only, for now" },
        { nodeId: "id-hub1", nodeName: "hub1", reason: "doesn't have the device gpu" },
      ],
    });
    renderPage(viewOf(w), "#/containers/mediaserver");
    await screen.findByRole("table");
    expect(screen.getByText(/^running /).textContent).toBe("running 0 of 1 copy");
  });

  it("says nothing more than the count when every copy runs", async () => {
    const w = container("whoami", IMAGE, [RUNNING], {
      fields: copiesOf(IMAGE, 1),
      unplaced: [{ nodeId: "id-2", nodeName: "node-2", reason: "can't run here: the image has no linux/arm64 build" }],
    });
    renderPage(viewOf(w));
    await screen.findByRole("table");
    expect(screen.getByText(/^running /).textContent).toBe("running 1 of 1 copy");
  });

  it("says under the count where a copy goes if its node goes down: the spares the leader recorded", async () => {
    const w = container("whoami", IMAGE, [], {
      fields: copiesOf(IMAGE, 1),
      nodes: [onNode(1, RUNNING, { nodeId: ELIGIBLE_ID, nodeName: "pi-garage" })],
      spares: { nodes: [{ nodeId: LEADER_ID, nodeName: "nuc-office" }] },
    });
    renderPage(viewOf(w));
    await screen.findByRole("table");
    expect(screen.getByText(/^running /).nextElementSibling?.textContent).toBe("if pi-garage goes down: nuc-office");
  });

  it("says nothing of a node going down while the leader has recorded no spares", async () => {
    const w = container("whoami", IMAGE, [], {
      fields: copiesOf(IMAGE, 1),
      nodes: [onNode(1, RUNNING, { nodeId: ELIGIBLE_ID, nodeName: "pi-garage" })],
    });
    renderPage(viewOf(w));
    await screen.findByRole("table");
    expect(screen.queryByText(/goes down/)).toBeNull();
  });

  it("says nothing of a node going down for a container on every node", async () => {
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING])));
    await screen.findByRole("table");
    expect(screen.queryByText(/goes down/)).toBeNull();
  });

  it("lists no nodes it does not run on in its head and rows", async () => {
    const fields = create(WorkloadFieldsSchema, {
      image: IMAGE,
      copies: 2,
      failover: Failover.MOVE,
      nodes: [ELIGIBLE_ID, REMOVED_ID],
    });
    const w = container("whoami", IMAGE, [RUNNING], {
      fields,
      removedNodes: [REMOVED_ID],
      unplaced: [{ nodeId: "id-2", nodeName: "node-2", reason: "not in this container's node list" }],
    });
    renderPage(viewOf(w));
    await screen.findByRole("table");
    expect(screen.queryByText(/Not running on/)).toBeNull();
    expect(within(screen.getByRole("table")).getAllByRole("row")).toHaveLength(2);
    expect(screen.getByText(/^running /).textContent).toBe("running 1 of 2 copies");
  });

  describe("its Cluster folders", () => {
    const { IN_SYNC, BEHIND, CATCHING_UP, DOWN, NOT_SYNCED } = ClusterCopyState;
    const HUB1 = "1d2c3b4a-5e6f-4a7b-8c9d-0e1f2a3b4c5d";
    const HUB2 = "2e3d4c5b-6f7a-4b8c-9d0e-1f2a3b4c5d6e";
    const GARAGE = "3f4e5d6c-7a8b-4c9d-8e0f-2a3b4c5d6e7f";

    // The database db, running on the worker pi-garage, with its Cluster
    // folders' copies on the store nodes hub1 and hub2 in the states given,
    // folder by folder.
    function db(states: Record<string, [ClusterCopyState, ClusterCopyState]>): Workload {
      return container("db", IMAGE, [], {
        fields: create(WorkloadFieldsSchema, {
          image: IMAGE,
          copies: 1,
          failover: Failover.MOVE,
          nodes: [GARAGE],
          cluster: Object.keys(states),
        }),
        nodes: [onNode(1, RUNNING, { nodeId: GARAGE, nodeName: "pi-garage" })],
        clusterCopies: Object.entries(states).flatMap(([folder, [hub1, hub2]]) => [
          { nodeId: HUB1, nodeName: "hub1", folder, state: hub1 },
          { nodeId: HUB2, nodeName: "hub2", folder, state: hub2 },
        ]),
      });
    }

    // The words under a folder, one item for each node.
    function copies(folder: string): string[] {
      const list = screen.getByRole("list", { name: `${folder} on each node` });
      return within(list)
        .getAllByRole("listitem")
        .map((item) => item.textContent ?? "");
    }

    it("lists each node's copy under each folder, in a few words", async () => {
      renderPage(viewOf(db({ "/config": [IN_SYNC, BEHIND], "/data": [IN_SYNC, CATCHING_UP] })), "#/containers/db");
      await screen.findByRole("table");
      expect(copies("/config")).toEqual(["hub1 in sync", "hub2 behind"]);
      expect(copies("/data")).toEqual(["hub1 in sync", "hub2 catching up"]);
    });

    it("says the copy in charge is not synced while the other copy's node is down", async () => {
      renderPage(viewOf(db({ "/config": [NOT_SYNCED, DOWN] })), "#/containers/db");
      await screen.findByRole("table");
      expect(copies("/config")).toEqual(["hub1 not synced", "hub2 down"]);
    });

    it("says nothing of copies for a container without Cluster folders", async () => {
      renderPage(viewOf(container("whoami", IMAGE, [RUNNING])));
      await screen.findByRole("table");
      expect(screen.queryByRole("list", { name: /on each node$/ })).toBeNull();
    });
  });

  it("shows the image's platforms under the image", async () => {
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING])));
    const platforms = (await screen.findByText("Platforms")).closest("p") as HTMLElement;
    expect(within(platforms).getAllByText(/^linux\//).map((tag) => tag.textContent)).toEqual([
      "linux/amd64",
      "linux/arm64/v8",
    ]);
  });

  it("says it is reading the image's platforms, not that it can't run, until they are read", async () => {
    renderPage(viewOf(container("whoami", IMAGE, [], { fields: copiesOf(IMAGE, 2), ...NOT_READ })));
    expect(await screen.findByText("running 0 of 2 copies")).toBeTruthy();
    expect(screen.getByText("reading the image's platforms")).toBeTruthy();
    expect(screen.queryByText("Platforms")).toBeNull();
  });

  it("shows why the image's platforms could not be read, and when the platforms it is placed by were read", async () => {
    const error = "can't read the image's platforms from docker.io: too many requests";
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING], { fields: copiesOf(IMAGE, 1), platformsError: error })));
    expect(await screen.findByText(error)).toBeTruthy();
    expect(screen.getByText("linux/arm64/v8")).toBeTruthy();
    expect(screen.getByText("Placed by the image's platforms as read 2026-12-04 09:05.")).toBeTruthy();
    expect(screen.getByText("running 1 of 1 copy")).toBeTruthy();
  });

  it("says a container whose image's platforms were never read runs nowhere until a read works", async () => {
    const error = "can't read the image's platforms from docker.io: no such image";
    renderPage(viewOf(container("whoami", IMAGE, [], { ...NOT_READ, platformsError: error })));
    expect(await screen.findByText(error)).toBeTruthy();
    expect(
      screen.getByText("The image's platforms have never been read, so it runs on no node until a read works."),
    ).toBeTruthy();
    expect(screen.queryByText("Platforms")).toBeNull();
    expect(screen.queryByText("reading the image's platforms")).toBeNull();
  });

  it("is not shown until the node snapshot is in, so no node of its list is called removed for want of the nodes", async () => {
    const fields = create(WorkloadFieldsSchema, {
      image: IMAGE,
      copies: 1,
      failover: Failover.MOVE,
      nodes: [ELIGIBLE_ID, REMOVED_ID],
    });
    const view = viewOf(container("whoami", IMAGE, [RUNNING], { fields, removedNodes: [REMOVED_ID] }));
    const nodes = new Feed<NodesServiceWatchResponse>();
    const watched = vi.fn((_req: unknown, ctx: { signal: AbortSignal }) => viewThenHold(view, ctx.signal));
    location.hash = "#/containers/whoami";
    const transport = fixtureTransport(undefined, {
      nodes: { watch: (_req, ctx) => nodes.serve(ctx.signal) },
      workloads: { watch: watched },
    });
    render(App, { props: { clients: createClients(transport) } });
    expect(await screen.findByText("Connecting to the cluster…")).toBeTruthy();
    await vi.waitFor(() => expect(watched).toHaveBeenCalled());
    expect(screen.queryByText(/removed|pi-garage/)).toBeNull();
    nodes.push(create(NodesServiceWatchResponseSchema, { event: { case: "snapshot", value: fixtureSnapshot() } }));
    await screen.findByRole("table");
    expect(settings()["Runs on"]).toContain("only on pi-garage, removed node 5e0c93d1…");
  });

  describe("its settings", () => {
    const { MOVE, STAY } = Failover;
    const FOLDER_ID = "4c5d6e7f-8a9b-4c0d-9e1f-2a3b4c5d6e7f";
    const GONE_ID = "9e8d7c6b-5a4f-4e3d-8c2b-1a0f9e8d7c6b";

    // Shows app1 with fields; the view has networkFolders.
    async function show(
      fields: MessageInitShape<typeof WorkloadFieldsSchema>,
      more: MessageInitShape<typeof WorkloadSchema> = {},
      networkFolders: MessageInitShape<typeof NetworkFolderSchema>[] = [],
    ): Promise<void> {
      const app1 = container("app1", IMAGE, [RUNNING], {
        fields: create(WorkloadFieldsSchema, { image: IMAGE, copies: 1, failover: MOVE, ...fields }),
        ...more,
      });
      renderPage(create(WorkloadsViewSchema, { workloads: [app1], networkFolders }), "#/containers/app1");
      await screen.findByRole("heading", { level: 2, name: "Settings" });
    }

    it("are only what the definition says: where it runs, for one that sets nothing else", async () => {
      await show({});
      expect(settings()).toEqual({ "Runs on": ["1 copy"] });
      expect(screen.queryAllByRole("textbox")).toEqual([]);
      expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    });

    it("give the command, the ports, the devices, the group, the kept logs and those only in the file", async () => {
      await show(
        {
          command: "serve --port 80",
          ports: [
            { host: 8080, container: 80, protocol: "tcp" },
            { host: 53, container: 53, protocol: "udp" },
          ],
          devices: ["gpu", "radio"],
          group: "media",
          keepLogs: true,
        },
        {
          fileOnly: [
            { line: 4, section: "Container", key: "User", value: "1000" },
            { line: 6, section: "Service", key: "Restart", value: "always" },
          ],
        },
      );
      expect(settings()).toMatchObject({
        Command: ["serve --port 80"],
        Ports: ["8080 → 80", "53 → 53/udp"],
        Devices: ["gpu", "radio"],
        Group: ["media"],
        Logs: ["kept"],
        Other: ["User = 1000", "Restart = always"],
      });
    });

    it("show a variable set twice and a host port published twice, as a file may have them", async () => {
      await show({
        ports: [
          { host: 8080, container: 80, protocol: "tcp" },
          { host: 8080, container: 80, protocol: "tcp" },
        ],
        environment: [
          { key: "A", value: "1" },
          { key: "A", value: "1" },
        ],
      });
      expect(settings()).toMatchObject({ Ports: ["8080 → 80", "8080 → 80"], Environment: ["A = 1", "A = 1"] });
    });

    it("give each folder's path and where it is kept, and say which are read only", async () => {
      await show(
        {
          local: ["/cache"],
          network: [
            { networkFolderId: FOLDER_ID, path: "/media", readOnly: true },
            { networkFolderId: FOLDER_ID, path: "/more" },
            { networkFolderId: REMOVED_ID, path: "/old" },
          ],
          cluster: ["/config"],
        },
        {},
        [
          { id: FOLDER_ID, name: "films", nodeId: LEADER_ID, nodeName: "nuc-office", path: "/srv/films" },
          { id: REMOVED_ID, name: "old", nodeId: REMOVED_ID, nodeRemoved: true, path: "/srv/old", readOnly: true },
        ],
      );
      expect(settings()["Folders"]).toEqual([
        "/cache Local",
        "/media Network: films (nuc-office:/srv/films) read only",
        "/more Network: films (nuc-office:/srv/films)",
        "/old Network: old (Removed node:/srv/old) read only",
        "/config Cluster",
      ]);
    });

    it("say so of an ID that no network folder has", async () => {
      await show({ network: [{ networkFolderId: GONE_ID, path: "/media" }] });
      expect(settings()["Folders"]).toEqual([`/media Network: unknown network folder ${GONE_ID}`]);
    });

    it("name the nodes it may run on, and those that are removed or unknown", async () => {
      await show(
        { copies: 2, failover: STAY, nodes: [ELIGIBLE_ID, REMOVED_ID, UNKNOWN_ID] },
        { removedNodes: [REMOVED_ID] },
      );
      expect(settings()["Runs on"]).toEqual([
        "2 copies",
        "only on pi-garage, removed node 5e0c93d1…, node 0a1b2c3d…",
        "waits for its node",
      ]);
    });

    it("say every node, and nothing of a node going away, for a container on every node", async () => {
      await show({ copies: 0, allNodes: true });
      expect(settings()["Runs on"]).toEqual(["every node"]);
    });

    it("follow the view", async () => {
      const feed = renderPage(viewOf(container("app1", IMAGE, [RUNNING])), "#/containers/app1");
      await screen.findByRole("table");
      expect(settings()["Runs on"]).toEqual(["every node"]);
      feed.push(watchMessage(viewOf(container("app1", IMAGE, [RUNNING], { version: "v2", fields: copiesOf(IMAGE, 3) }))));
      await vi.waitFor(() => expect(settings()["Runs on"]?.[0]).toBe("3 copies"));
    });
  });

  describe("its secrets", () => {
    // A container that takes TOKEN from the secret app1/TOKEN, and
    // /etc/app/key from shared/key.
    function withSecrets(name: string, more: MessageInitShape<typeof WorkloadSchema> = {}): Workload {
      return container(name, IMAGE, [RUNNING], {
        fields: create(WorkloadFieldsSchema, {
          image: IMAGE,
          copies: 1,
          failover: Failover.MOVE,
          environment: [
            { key: "TZ", value: "UTC" },
            { key: "TOKEN", secret: "app1/TOKEN" },
          ],
          secretFiles: [{ path: "/etc/app/key", secret: "shared/key", mode: 0o400 }],
        }),
        ...more,
      });
    }

    // Shows app1 in view, with the cluster's secrets answering as given.
    async function show(secrets: FixtureOverrides["secrets"], view = viewOf(withSecrets("app1"))) {
      const feed = renderPage(view, "#/containers/app1", {}, secrets);
      await screen.findByRole("heading", { level: 2, name: "Settings" });
      return feed;
    }

    const listing = (...names: string[]) => ({ listNames: () => ({ names }) });
    const BOTH = listing("app1/TOKEN", "shared/key");

    async function open(secret = "app1/TOKEN"): Promise<HTMLElement> {
      await fireEvent.click(screen.getByRole("button", { name: `Set… ${secret}` }));
      return screen.findByRole("dialog", { name: `Set ${secret}` });
    }

    const valueBox = (dialog: HTMLElement) => within(dialog).getByLabelText("Value") as HTMLInputElement;
    const type = (dialog: HTMLElement, value: string) => fireEvent.input(valueBox(dialog), { target: { value } });
    const choose = (dialog: HTMLElement, file: File) =>
      fireEvent.change(within(dialog).getByLabelText("Or a file"), { target: { files: [file] } });
    const send = (dialog: HTMLElement) => fireEvent.click(within(dialog).getByRole("button", { name: "Set" }));
    const setSpy = () => vi.fn((_req: SecretsServiceSetRequest) => ({}));

    it("show by name beside their variable or file, with no mark while they have values", async () => {
      const listNames = vi.fn(() => ({ names: ["app1/TOKEN", "shared/key"] }));
      await show({ listNames });
      await vi.waitFor(() => expect(listNames).toHaveBeenCalled());
      await settled();
      expect(settings()).toMatchObject({
        Environment: ["TZ = UTC", "TOKEN = secret app1/TOKEN Set…"],
        "Secret files": ["/etc/app/key secret shared/key Set…"],
      });
    });

    it("say which has no value yet, until one is set", async () => {
      const names = ["shared/key"];
      const set = vi.fn((req: SecretsServiceSetRequest) => {
        names.push(req.name);
        return {};
      });
      await show({ listNames: () => ({ names }), set });
      expect((await screen.findByText("no value yet")).closest("dd")?.textContent).toContain("app1/TOKEN");
      const dialog = await open();
      expect(within(dialog).getByText(sentence("app1 can't start without it"))).toBeTruthy();
      await type(dialog, "x");
      await send(dialog);
      await vi.waitFor(() => expect(screen.queryByText("no value yet")).toBeNull());
    });

    it("are listed again as a copy's state changes, for a value set elsewhere", async () => {
      let names = ["shared/key"];
      const feed = await show({ listNames: () => ({ names }) });
      await screen.findByText("no value yet");
      names = ["app1/TOKEN", "shared/key"];
      feed.push(watchMessage(viewOf(withSecrets("app1", { nodes: [onNode(1, STARTING)] }))));
      await vi.waitFor(() => expect(screen.queryByText("no value yet")).toBeNull());
    });

    it("say why they could not be listed, and mark none", async () => {
      await show({
        listNames: () => {
          throw new ConnectError("the store is closed", Code.Internal);
        },
      });
      expect((await screen.findByRole("alert")).textContent).toBe("Can't list the secrets: the store is closed");
      expect(screen.queryByText("no value yet")).toBeNull();
    });

    it("are not listed for a container that uses none", async () => {
      const listNames = vi.fn(() => ({ names: [] }));
      await show({ listNames }, viewOf(container("app1", IMAGE, [RUNNING])));
      await settled();
      expect(listNames).not.toHaveBeenCalled();
    });

    it("take a typed value in a password box, sent exactly as typed", async () => {
      const set = setSpy();
      await show({ ...BOTH, set });
      const dialog = await open();
      expect(valueBox(dialog).type).toBe("password");
      await type(dialog, "  pä ss  ");
      await send(dialog);
      await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
      expect(set).toHaveBeenCalledTimes(1);
      expect(set.mock.calls[0]?.[0].name).toBe("app1/TOKEN");
      expect(new TextDecoder().decode(set.mock.calls[0]?.[0].value)).toBe("  pä ss  ");
    });

    it("take a file's exact bytes, UTF-8 or not", async () => {
      const set = setSpy();
      await show({ ...BOTH, set });
      const dialog = await open("shared/key");
      const bytes = [0xff, 0xfe, 0x00, 0x0d, 0x0a, 0x80];
      await choose(dialog, new File([new Uint8Array(bytes)], "key.bin"));
      await send(dialog);
      await vi.waitFor(() => expect(set).toHaveBeenCalledTimes(1));
      expect(set.mock.calls[0]?.[0].name).toBe("shared/key");
      expect([...(set.mock.calls[0]?.[0].value ?? [])]).toEqual(bytes);
    });

    it("take the typed value or the file, whichever came last", async () => {
      const set = setSpy();
      await show({ ...BOTH, set });
      let dialog = await open();
      await type(dialog, "typed");
      await choose(dialog, new File(["filed"], "key"));
      expect(valueBox(dialog).value).toBe("");
      await send(dialog);
      await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
      dialog = await open();
      await choose(dialog, new File(["filed"], "key"));
      await type(dialog, "typed");
      await send(dialog);
      await vi.waitFor(() => expect(set).toHaveBeenCalledTimes(2));
      expect(set.mock.calls.map(([req]) => new TextDecoder().decode(req.value))).toEqual(["filed", "typed"]);
    });

    it("refuse an empty value, and one over 64 KiB, before sending", async () => {
      const set = setSpy();
      await show({ ...BOTH, set });
      const dialog = await open();
      const alert = () => within(dialog).getByRole("alert").textContent;
      await send(dialog);
      expect(alert()).toBe("The value is empty.");
      await choose(dialog, new File([], "empty"));
      await send(dialog);
      expect(alert()).toBe("The value is empty.");
      await choose(dialog, new File([new Uint8Array(65537)], "large"));
      await send(dialog);
      expect(alert()).toBe("The value is over 64 KiB.");
      await type(dialog, "é".repeat(32769));
      await send(dialog);
      expect(alert()).toBe("The value is over 64 KiB.");
      expect(set).not.toHaveBeenCalled();
      await choose(dialog, new File([new Uint8Array(65536)], "fits"));
      await send(dialog);
      await vi.waitFor(() => expect(set).toHaveBeenCalledTimes(1));
    });

    it("say why a file can't be read", async () => {
      const set = setSpy();
      await show({ ...BOTH, set });
      const dialog = await open();
      const file = new File(["x"], "key.bin");
      file.arrayBuffer = () => Promise.reject(new Error("it moved"));
      await choose(dialog, file);
      await send(dialog);
      expect((await within(dialog).findByRole("alert")).textContent).toBe("Can't read key.bin: it moved");
      expect(set).not.toHaveBeenCalled();
    });

    it("say why a value was not set, and keep the dialog", async () => {
      await show({
        ...BOTH,
        set: () => {
          throw new ConnectError("the secret store can't be reached now", Code.Unavailable);
        },
      });
      const dialog = await open();
      await type(dialog, "x");
      await send(dialog);
      expect((await within(dialog).findByRole("alert")).textContent).toBe(
        "Can't save now. (the secret store can't be reached now)",
      );
      expect(valueBox(dialog).value).toBe("x");
    });

    it.each([
      ["paste", "clipboardData"],
      ["drop", "dataTransfer"],
    ] as const)("refuse a %s of several lines into the password box, and take one line", async (kind, data) => {
      await show(BOTH);
      const dialog = await open();
      const box = valueBox(dialog);
      await type(dialog, "before");
      // Whether the browser goes on to put text in the box.
      const taken = (text: string) => fireEvent[kind](box, { [data]: { getData: () => text } });
      for (const text of ["line 1\nline 2", "line 1\r\nline 2", "line 1\rline 2"]) {
        expect(await taken(text)).toBe(false);
        expect(within(dialog).getByRole("alert").textContent).toBe("Several lines: choose a file");
        expect(box.value).toBe("before");
      }
      expect(await taken("one line")).toBe(true);
      await type(dialog, "one line");
      expect(within(dialog).queryByRole("alert")).toBeNull();
    });

    it("drop a value typed as the dialog closes", async () => {
      const set = setSpy();
      await show({ ...BOTH, set });
      const first = await open();
      await type(first, "typed");
      await fireEvent.click(within(first).getByRole("button", { name: "Cancel" }));
      await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
      expect(valueBox(await open()).value).toBe("");
      expect(set).not.toHaveBeenCalled();
    });

    it("say which containers use one, and when each gets the new value", async () => {
      await show(BOTH, viewOf(withSecrets("app1"), withSecrets("app2"), withSecrets("app3", { stopped: true })));
      await settled();
      const dialog = await open();
      expect(within(dialog).getByText(sentence("Used by app1, app2, app3"))).toBeTruthy();
      expect(within(dialog).getByText(sentence("Restarts app1, app2 at once"))).toBeTruthy();
      expect(within(dialog).getByText(sentence("app3 gets it when started"))).toBeTruthy();
    });

    it("count a container on the network of one that uses it among those restarted, or that can't start", async () => {
      const onNetwork = container("app2", IMAGE, [RUNNING], {
        fileOnly: [{ line: 5, section: "Container", key: "Network", value: "app1.container" }],
      });
      await show(listing("shared/key"), viewOf(withSecrets("app1"), onNetwork));
      await screen.findByText("no value yet");
      let dialog = await open("shared/key");
      expect(within(dialog).queryByText(/Used by/)).toBeNull();
      expect(within(dialog).getByText(sentence("Restarts app1, app2 at once"))).toBeTruthy();
      await fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
      dialog = await open("app1/TOKEN");
      expect(within(dialog).getByText(sentence("app1, app2 can't start without it"))).toBeTruthy();
    });

    it("say only when it takes effect for one that no other container uses", async () => {
      await show(BOTH, viewOf(withSecrets("app1"), container("app2", IMAGE, [RUNNING])));
      await settled();
      const dialog = await open();
      expect(within(dialog).queryByText(/Used by/)).toBeNull();
      expect(within(dialog).getByText(sentence("Restarts app1 at once"))).toBeTruthy();
    });
  });

  describe("its file", () => {
    it("is shown whole, folded, and downloads as <name>.container", async () => {
      const file = "# é & <b>\n[Container]\nImage=app\nEnvironment=A=100%\n";
      renderPage(viewOf(container("app1", IMAGE, [RUNNING], { file })), "#/containers/app1");
      const link = (await screen.findByRole("link", { name: "Download app1.container" })) as HTMLAnchorElement;
      expect(link.download).toBe("app1.container");
      expect(decodeURIComponent(link.href.slice(link.href.indexOf(",") + 1))).toBe(file);
      const pre = document.querySelector("pre");
      expect(pre?.textContent).toBe(file);
      expect(pre?.closest("details")?.open).toBe(false);
      expect(screen.queryByText("Homestead ignores these lines:")).toBeNull();
    });

    it("has the lines Homestead ignores listed under it", async () => {
      const ignored = [{ line: 3, message: "AutoUpdate= does nothing here" }];
      renderPage(viewOf(container("app1", IMAGE, [RUNNING], { ignored })), "#/containers/app1");
      const list = await screen.findByRole("list", { name: "Homestead ignores these lines:" });
      expect(within(list).getAllByRole("listitem").map((l) => l.textContent)).toEqual([
        "line 3: AutoUpdate= does nothing here",
      ]);
    });
  });

  describe("Stop, Start and Restart", () => {
    const button = (name: string) => screen.getByRole("button", { name }) as HTMLButtonElement;
    const disabled = () => ["Stop", "Start", "Restart"].filter((name) => button(name).disabled);
    const web = (stopped: boolean, state: WorkloadState) =>
      viewOf(container("web", IMAGE, [state], { fields: copiesOf(IMAGE, 1), stopped }));

    it("stops, restarts and starts the container, greying out what can't work", async () => {
      const calls: string[] = [];
      const answer = (action: string) => (req: { name: string }) => {
        calls.push(`${action} ${req.name}`);
        return {};
      };
      const feed = renderPage(web(false, RUNNING), "#/containers/web", {
        stop: answer("stop"),
        start: answer("start"),
        restart: answer("restart"),
      });
      await screen.findByRole("table");
      expect(disabled()).toEqual(["Start"]);
      await fireEvent.click(button("Restart"));
      await vi.waitFor(() => expect(disabled()).toEqual(["Start"]));
      await fireEvent.click(button("Stop"));
      await vi.waitFor(() => expect(calls).toEqual(["restart web", "stop web"]));

      feed.push(watchMessage(web(true, STOPPED)));
      expect(await screen.findByText("stopped", { selector: "p" })).toBeTruthy();
      expect(disabled()).toEqual(["Stop", "Restart"]);
      await fireEvent.click(button("Start"));
      await vi.waitFor(() => expect(calls).toEqual(["restart web", "stop web", "start web"]));
    });

    it("shows why the call was refused", async () => {
      renderPage(web(false, RUNNING), "#/containers/web", {
        restart: () => {
          throw new ConnectError("web is stopped", Code.FailedPrecondition);
        },
      });
      await screen.findByRole("table");
      await fireEvent.click(button("Restart"));
      expect((await screen.findByRole("alert")).textContent).toBe("web is stopped");
    });
  });

  describe("its image's updates", () => {
    const HEX = "3f9c2a1b7d0e4c8a9b1f2e3d4c5b6a7980716253a4b5c6d7e8f90a1b2c3d4e5f";
    const RUNS = `docker.io/traefik/whoami@sha256:${HEX}`;
    const button = (name: string) => screen.getByRole("button", { name }) as HTMLButtonElement;
    const available = { container: "app1", image: IMAGE, state: ImageCheck_State.UPDATE_AVAILABLE, version: "1.2", newVersion: "1.3" };

    function app1(more: MessageInitShape<typeof WorkloadSchema> = {}): Workload {
      return container("app1", IMAGE, [RUNNING], { fields: copiesOf(IMAGE, 1), ...more });
    }

    it("shows the file's image, and shortly the one an update had it run", async () => {
      renderPage(viewOf(app1({ runningImage: RUNS })), "#/containers/app1");
      const digest = await screen.findByText("3f9c2a1b7d0e");
      expect(digest.title).toBe(RUNS);
      expect(digest.closest("p")?.textContent?.replace(/\s+/g, " ").trim()).toBe(`${IMAGE} runs 3f9c2a1b7d0e`);
    });

    it.each([
      ["never checked", {}],
      ["up to date", { imageCheck: { ...available, state: ImageCheck_State.CURRENT } }],
      ["one that can't be told", { imageCheck: { ...available, state: ImageCheck_State.UNKNOWN, error: "no answer" } }],
    ])("offers nothing for an image %s with none before it", async (_, more) => {
      renderPage(viewOf(app1(more)), "#/containers/app1");
      await screen.findByRole("table");
      expect(screen.queryByRole("button", { name: "Update" })).toBeNull();
      expect(screen.queryByRole("button", { name: "Go back" })).toBeNull();
      expect(screen.queryByText(/^Update available|^Up to date|^Unknown/)).toBeNull();
    });

    it("updates once confirmed, naming the containers on its network that restart too", async () => {
      const updateImage = vi.fn((_req: { name: string }) => ({}));
      const network = (value: string) => [{ line: 4, section: "Container", key: "Network", value }];
      renderPage(
        viewOf(app1({ imageCheck: available }), container("app2", IMAGE, [RUNNING], { fileOnly: network("app1.container") }), container("app3", IMAGE, [RUNNING])),
        "#/containers/app1",
        { updateImage },
      );
      expect(await screen.findByText("Update available 1.2 → 1.3")).toBeTruthy();
      await fireEvent.click(button("Update"));
      const dialog = screen.getByRole("dialog", { name: "Update app1?" });
      expect(within(dialog).getByText(sentence("Restarts app1, app2 once downloaded"))).toBeTruthy();
      expect(updateImage).not.toHaveBeenCalled();
      await fireEvent.click(within(dialog).getByRole("button", { name: "Update" }));
      await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
      expect(updateImage.mock.calls[0]?.[0]).toMatchObject({ name: "app1" });
    });

    it("goes back once confirmed, saying the data is not changed back", async () => {
      const goBack = vi.fn((_req: { name: string }) => ({}));
      renderPage(viewOf(app1({ runningImage: RUNS, canGoBack: true })), "#/containers/app1", { goBack });
      await fireEvent.click(await screen.findByRole("button", { name: "Go back" }));
      const dialog = screen.getByRole("dialog", { name: "Go back to app1's previous image?" });
      expect(within(dialog).getByText(sentence("Restarts app1 once downloaded"))).toBeTruthy();
      expect(within(dialog).getByText("The app's data is not changed back")).toBeTruthy();
      expect(goBack).not.toHaveBeenCalled();
      await fireEvent.click(within(dialog).getByRole("button", { name: "Go back" }));
      await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
      expect(goBack.mock.calls[0]?.[0]).toMatchObject({ name: "app1" });
    });

    it("says that a stopped container stays stopped", async () => {
      renderPage(viewOf(app1({ imageCheck: available, stopped: true })), "#/containers/app1");
      await fireEvent.click(await screen.findByRole("button", { name: "Update" }));
      const dialog = screen.getByRole("dialog");
      expect(within(dialog).getByText("Stays stopped")).toBeTruthy();
      expect(dialog.textContent).not.toContain("Restarts");
    });

    it("greys both out while the nodes download, saying so", async () => {
      const imageChange = { state: ImageChange_State.DOWNLOADING };
      renderPage(viewOf(app1({ imageCheck: available, canGoBack: true, imageChange })), "#/containers/app1");
      const why = await screen.findByText("Downloading");
      expect(screen.queryByText(/^Update available/)).toBeNull();
      for (const name of ["Update", "Go back"]) {
        expect(button(name).disabled).toBe(true);
        expect(document.getElementById(button(name).getAttribute("aria-describedby") ?? "")?.contains(why)).toBe(true);
      }
    });

    it("says why the last change failed, and offers it again", async () => {
      const imageChange = { state: ImageChange_State.FAILED, error: "node-2: no space left" };
      renderPage(viewOf(app1({ imageCheck: available, imageChange })), "#/containers/app1");
      expect(await screen.findByText("Image not changed: node-2: no space left")).toBeTruthy();
      expect(button("Update").disabled).toBe(false);
      expect(button("Update").hasAttribute("aria-describedby")).toBe(false);
    });

    describe("in the open dialog", () => {
      const network = [{ line: 4, section: "Container", key: "Network", value: "app1.container" }];
      const app2 = container("app2", IMAGE, [RUNNING], { fileOnly: network });

      // Opens the dialog of the button called name, for app1 as more says.
      async function open(name: "Update" | "Go back", more: MessageInitShape<typeof WorkloadSchema>, workloads: FixtureOverrides["workloads"] = {}) {
        const feed = renderPage(viewOf(app1(more)), "#/containers/app1", workloads);
        await fireEvent.click(await screen.findByRole("button", { name }));
        const dialog = screen.getByRole("dialog");
        return {
          dialog,
          confirm: () => within(dialog).queryByRole("button", { name }) as HTMLButtonElement | null,
          show: (...now: Workload[]) => feed.push(watchMessage(viewOf(...now))),
        };
      }

      it("names what restarts as the view changes, and says once it is stopped", async () => {
        const { dialog, show } = await open("Update", { imageCheck: available });
        expect(within(dialog).getByText(sentence("Restarts app1 once downloaded"))).toBeTruthy();
        show(app1({ imageCheck: available }), app2);
        expect(await within(dialog).findByText(sentence("Restarts app1, app2 once downloaded"))).toBeTruthy();
        show(app1({ imageCheck: available, stopped: true }), app2);
        expect(await within(dialog).findByText("Stays stopped")).toBeTruthy();
        expect(dialog.textContent).not.toContain("Restarts");
      });

      it.each<["Update" | "Go back", string, MessageInitShape<typeof WorkloadSchema>]>([
        ["Update", "Downloading", { imageCheck: available, canGoBack: true, imageChange: { state: ImageChange_State.DOWNLOADING } }],
        ["Go back", "Downloading", { imageCheck: available, canGoBack: true, imageChange: { state: ImageChange_State.DOWNLOADING } }],
        ["Update", "No update now", { canGoBack: true }],
        ["Go back", "Nothing to go back to", { imageCheck: available }],
      ])("greys out %s, saying %s, once it can't work", async (name, why, more) => {
        const { dialog, confirm, show } = await open(name, { imageCheck: available, canGoBack: true });
        expect(confirm()?.disabled).toBe(false);
        show(app1(more));
        expect(await within(dialog).findByText(why)).toBeTruthy();
        expect(confirm()?.disabled).toBe(true);
        expect(dialog.textContent).not.toContain("Restarts");
        show(app1({ imageCheck: available, canGoBack: true }));
        await vi.waitFor(() => expect(confirm()?.disabled).toBe(false));
      });

      it("says that the container was removed, with only Cancel", async () => {
        const { dialog, show } = await open("Update", { imageCheck: available });
        show(app2);
        expect(await within(dialog).findByText("Removed")).toBeTruthy();
        expect(within(dialog).getAllByRole("button").map((b) => b.textContent)).toEqual(["Cancel"]);
        await fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
        expect(screen.queryByRole("dialog")).toBeNull();
      });

      it.each<[string, () => Workload[]]>([
        ["downloading", () => [app1({ imageCheck: available, imageChange: { state: ImageChange_State.DOWNLOADING } })]],
        ["done", () => [app1({ runningImage: RUNS, canGoBack: true })]],
        ["gone", () => [app2]],
      ])("closes as the call answers, though the view had it %s first", async (_, now) => {
        const answer = held<{ image: string }>();
        const { dialog, confirm, show } = await open("Update", { imageCheck: available }, { updateImage: () => answer.promise });
        await fireEvent.click(confirm()!);
        show(...now());
        await vi.waitFor(() => expect(dialog.textContent).not.toContain("Restarts"));
        expect(screen.getByRole("dialog")).toBe(dialog);
        answer.resolve({ image: RUNS });
        await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
        expect(screen.queryByRole("alert")).toBeNull();
      });
    });

    it("shows in the dialog why a change was refused, and stays", async () => {
      renderPage(viewOf(app1({ imageCheck: available })), "#/containers/app1", {
        updateImage: () => {
          throw new ConnectError("registry.example.com didn't answer", Code.Unavailable);
        },
      });
      await fireEvent.click(await screen.findByRole("button", { name: "Update" }));
      const dialog = screen.getByRole("dialog");
      await fireEvent.click(within(dialog).getByRole("button", { name: "Update" }));
      expect((await within(dialog).findByRole("alert")).textContent).toBe(
        "Can't change the image now. (registry.example.com didn't answer)",
      );
    });
  });

  describe("a copy that waits for its node", () => {
    // db: two copies that wait for their node, one of them on node-2, which
    // is offline.
    function waiting() {
      return container("db", IMAGE, [], {
        fields: copiesOf(IMAGE, 2, Failover.STAY),
        nodes: [onNode(1, RUNNING), onNode(2, OFFLINE, { detail: "waiting for node-2" })],
      });
    }

    it("offers Move to another node, which asks first, then calls Move for the node", async () => {
      const move = vi.fn((_req: WorkloadsServiceMoveRequest) => ({}));
      renderPage(viewOf(waiting()), "#/containers/db", { move });
      await screen.findByRole("table");
      expect(within(rowOf("node-1")).queryByRole("button")).toBeNull();
      expect(within(rowOf("node-2")).getByText("waiting for node-2")).toBeTruthy();
      await fireEvent.click(within(rowOf("node-2")).getByRole("button", { name: "Move to another node…" }));
      const dialog = await screen.findByRole("dialog");
      expect(within(dialog).getByRole("heading", { name: "Move db's copy off node-2?" })).toBeTruthy();
      expect(dialog.textContent).toMatch(/goes to another node/);
      expect(dialog.textContent).toMatch(/node-2 removes its copy when it is back/);
      expect(move).not.toHaveBeenCalled();
      await fireEvent.click(within(dialog).getByRole("button", { name: "Move" }));
      await vi.waitFor(() => expect(move).toHaveBeenCalledTimes(1));
      expect(move.mock.calls[0]?.[0]).toMatchObject({ name: "db", nodeId: "id-2" });
      await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    });

    it("shows why Move was refused in the dialog, and stays", async () => {
      const why = "no other node can take db's copy from node-2: node-3: port 5432/tcp is used here by pg";
      renderPage(viewOf(waiting()), "#/containers/db", {
        move: () => {
          throw new ConnectError(why, Code.FailedPrecondition);
        },
      });
      await screen.findByRole("table");
      await fireEvent.click(within(rowOf("node-2")).getByRole("button", { name: "Move to another node…" }));
      const dialog = await screen.findByRole("dialog");
      await fireEvent.click(within(dialog).getByRole("button", { name: "Move" }));
      expect((await within(dialog).findByRole("alert")).textContent).toBe(`This copy can't move now. (${why})`);
    });

    it("is not offered for a Failover=move copy, whose node is offline, as it moves on its own", async () => {
      const w = container("web", IMAGE, [], {
        fields: copiesOf(IMAGE, 2, Failover.MOVE),
        nodes: [onNode(1, RUNNING), onNode(2, OFFLINE)],
      });
      renderPage(viewOf(w), "#/containers/web");
      await screen.findByRole("table");
      expect(within(rowOf("node-2")).queryByRole("button")).toBeNull();
    });
  });

  it("shows a row for each state, in plain words", async () => {
    const states = [RUNNING, STARTING, STOPPED, FAILED, BLOCKED, NO_REPORT, OFFLINE];
    renderPage(viewOf(container("whoami", "traefik/whoami", states)));
    await screen.findByRole("table");
    const words = states.map((_, i) => within(rowOf(`node-${i + 1}`)).getAllByRole("cell")[1]?.textContent?.trim());
    expect(words.map((w) => w?.split(/\s/)[0])).toEqual([
      "running",
      "starting",
      "stopped",
      "failed",
      "blocked",
      "no",
      "offline",
    ]);
    expect(within(rowOf("node-6")).getByText("no report")).toBeTruthy();
  });

  it("shows how long a running container has been up, and its restarts", async () => {
    const w = container("whoami", "traefik/whoami", [], {
      nodes: [onNode(1, RUNNING, { runningSince: secondsAgo(3 * 3600 + 12 * 60 + 5), restarts: 2 })],
    });
    renderPage(viewOf(w));
    await screen.findByRole("table");
    const cells = within(rowOf("node-1")).getAllByRole("cell");
    expect(cells[2]?.textContent).toBe("3 h 12 min");
    expect(cells[3]?.textContent).toBe("2");
  });

  it("leaves the restarts blank for a node that is offline or has not reported", async () => {
    renderPage(viewOf(container("whoami", "traefik/whoami", [RUNNING, OFFLINE, NO_REPORT])));
    await screen.findByRole("table");
    const restarts = (node: string) => within(rowOf(node)).getAllByRole("cell")[3]?.textContent;
    expect([restarts("node-1"), restarts("node-2"), restarts("node-3")]).toEqual(["0", "", ""]);
  });

  it("links each copy's web pages, as the server gives them", async () => {
    const w = container("whoami", "traefik/whoami", [], {
      nodes: [onNode(1, RUNNING, { links: [{ url: "https://node-1.local:8443/admin", label: ":8443/admin" }] }), onNode(2, STOPPED)],
    });
    renderPage(viewOf(w));
    await screen.findByRole("table");
    const link = within(rowOf("node-1")).getByRole("link", { name: ":8443/admin" });
    expect(link.getAttribute("href")).toBe("https://node-1.local:8443/admin");
    expect(within(rowOf("node-2")).queryAllByRole("link")).toHaveLength(0);
  });

  it("links a blocked row to the Doctor", async () => {
    renderPage(viewOf(container("whoami", "traefik/whoami", [BLOCKED])));
    await screen.findByRole("table");
    const link = within(rowOf("node-1")).getByRole("link", { name: "blocked" }) as HTMLAnchorElement;
    expect(link.getAttribute("href")).toBe("#/doctor");
  });

  // The words are the daemon's (internal/daemon/folders.go, storageShare).
  it.each(["hub1 is offline", "its network folder's node was removed"])(
    "says a copy waits while the node of a share it uses is down: %s",
    async (words) => {
      const w = container("whoami", "traefik/whoami", [], { nodes: [onNode(1, BLOCKED, { detail: words })] });
      renderPage(viewOf(w));
      await screen.findByRole("table");
      const row = rowOf("node-1");
      expect(within(row).getByRole("link", { name: "blocked" })).toBeTruthy();
      expect(within(row).getByText(words)).toBeTruthy();
    },
  );

  it("shows why a failed container failed and when it tries again", async () => {
    const w = container("whoami", "traefik/whoami", [], {
      nodes: [onNode(1, FAILED, { detail: "image not found", nextStart: secondsAhead(30) })],
    });
    renderPage(viewOf(w));
    await screen.findByRole("table");
    const row = rowOf("node-1");
    expect(within(row).getByText("image not found")).toBeTruthy();
    expect(within(row).getByText(/^trying again in (29|30) s$/)).toBeTruthy();
  });

  it("shows a failed container's lines one per line", async () => {
    const w = container("whoami", "traefik/whoami", [], {
      nodes: [onNode(1, FAILED, { detail: "failed: reading the settings\nno settings file" })],
    });
    renderPage(viewOf(w));
    await screen.findByRole("table");
    const detail = within(rowOf("node-1")).getByText(/reading the settings/).closest(".detail") as HTMLElement;
    expect(detail.textContent).toContain("reading the settings\nno settings file");
    expect(getComputedStyle(detail).whiteSpace).toBe("pre-line");
  });

  it("confirms a removal, naming the container and its nodes, then calls Remove and goes to the list", async () => {
    const remove = vi.fn((_req: { name: string }) => ({}));
    renderPage(viewOf(container("whoami", "traefik/whoami", [RUNNING, RUNNING, FAILED, BLOCKED])), "#/containers/whoami", {
      remove,
    });
    await screen.findByRole("table");
    await fireEvent.click(screen.getByRole("button", { name: "Remove…" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByRole("heading", { name: "Remove whoami?" })).toBeTruthy();
    expect(within(dialog).getByText(/running on 2 nodes now/)).toBeTruthy();
    expect(remove).not.toHaveBeenCalled();
    await fireEvent.click(within(dialog).getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(remove).toHaveBeenCalledTimes(1));
    expect(remove.mock.calls[0]?.[0]).toMatchObject({ name: "whoami" });
    await vi.waitFor(() => expect(location.hash).toBe("#/containers"));
  });

  it("offers to delete the folders and secrets of a container with folders in the removal's box", async () => {
    const fields = create(WorkloadFieldsSchema, { image: IMAGE, copies: 1, failover: Failover.MOVE, local: ["/data"] });
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING], { fields })));
    await screen.findByRole("table");
    await fireEvent.click(screen.getByRole("button", { name: "Remove…" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByRole("checkbox", { name: "Also delete its folders and secrets" })).toBeTruthy();
  });

  it("shows a failed Remove's error in the dialog and stays", async () => {
    renderPage(viewOf(container("whoami", "traefik/whoami", [RUNNING])), "#/containers/whoami", {
      remove: () => {
        throw new ConnectError("no such thing", Code.NotFound);
      },
    });
    await screen.findByRole("table");
    await fireEvent.click(screen.getByRole("button", { name: "Remove…" }));
    const dialog = await screen.findByRole("dialog");
    await fireEvent.click(within(dialog).getByRole("button", { name: "Remove" }));
    expect((await within(dialog).findByRole("alert")).textContent).toMatch(/no such thing/);
    expect(location.hash).toBe("#/containers/whoami");
  });

  it("says there is no such container once the view has arrived", async () => {
    renderPage(viewOf(container("hello", "busybox", [RUNNING])), "#/containers/ghost");
    expect(await screen.findByText("No container called ghost")).toBeTruthy();
  });

  it("shows loading before the view arrives", async () => {
    renderPage(undefined, "#/containers/ghost");
    expect(await screen.findByText("Loading…")).toBeTruthy();
    expect(screen.queryByText(/No container called/)).toBeNull();
  });
});
