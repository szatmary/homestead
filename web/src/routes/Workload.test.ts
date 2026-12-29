import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "../App.svelte";
import {
  NodesServiceWatchResponseSchema,
  ClusterCopyState,
  WorkloadFieldsSchema,
  WorkloadSettingSchema,
  WorkloadsServiceLogsResponseSchema,
  WorkloadsServiceWatchResponseSchema,
  type NodesServiceWatchResponse,
  type WorkloadsServiceFileFromFieldsRequest,
  type WorkloadsServiceLogsResponse,
  type WorkloadsServiceMoveRequest,
  type WorkloadsServiceUpdateRequest,
  type WorkloadsServiceWatchResponse,
  type Workload,
  type WorkloadsView,
} from "../gen/homestead/v1/public_pb";
import { Failover, LogSource, WorkloadState } from "../gen/homestead/v1/records_pb";
import { createClients } from "../lib/api";
import { Feed } from "../testing/feed";
import {
  ELIGIBLE_ID,
  fixtureSnapshot,
  LEADER_ID,
  fixtureTransport,
  REMOVED_ID,
  viewThenHold,
  type FixtureOverrides,
} from "../testing/fixtures";
import { container, copiesOf, NOT_READ, onNode, secondsAgo, secondsAhead, viewOf } from "../testing/workloads";

const { RUNNING, FAILED, BLOCKED, STARTING, STOPPED, NO_REPORT, OFFLINE } = WorkloadState;

const IMAGE = "docker.io/traefik/whoami:v1.10";

// Shows the page at hash, with view as the first Watch message (none when
// undefined), and workloads answering its other calls. Returns the Watch
// feed, for later views.
function renderPage(
  view: WorkloadsView | undefined,
  hash = "#/containers/whoami",
  workloads: FixtureOverrides["workloads"] = {},
): Feed<WorkloadsServiceWatchResponse> {
  location.hash = hash;
  const feed = new Feed<WorkloadsServiceWatchResponse>();
  if (view !== undefined) feed.push(watchMessage(view));
  const transport = fixtureTransport(undefined, {
    workloads: { watch: (_req, ctx) => feed.serve(ctx.signal), ...workloads },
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

function tab(name: "Form" | "File"): HTMLElement {
  return screen.getByRole("tab", { name });
}

function imageBox(): HTMLInputElement {
  return screen.getByLabelText("Image") as HTMLInputElement;
}

function saveButton(): HTMLButtonElement {
  return screen.getByRole("button", { name: "Save" }) as HTMLButtonElement;
}

function nodeBox(name: string): HTMLInputElement {
  const list = screen.getByRole("group", { name: "Only on these nodes" });
  return within(list).getByRole("checkbox", { name }) as HTMLInputElement;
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

  it("has no Edit link, and no page at the hash that was the editor's", async () => {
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

  it("lists no nodes it does not run on, nor a removed node of its list", async () => {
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
    expect(screen.queryByText(/was removed/)).toBeNull();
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
    expect(nodeBox("pi-garage").checked).toBe(true);
    expect(nodeBox("removed node 5e0c93d1…").checked).toBe(true);
  });

  describe("its definition", () => {
    it("is on an editable Form tab, which lists the settings only in the file, and on the File tab", async () => {
      const w = container("whoami", "traefik/whoami", [RUNNING], {
        fileOnly: [create(WorkloadSettingSchema, { line: 4, section: "Service", key: "Restart", value: "always" })],
      });
      renderPage(viewOf(w));
      await screen.findByRole("table");
      expect(tab("Form").getAttribute("aria-selected")).toBe("true");
      await vi.waitFor(() => expect(imageBox().value).toBe("traefik/whoami"));
      expect(imageBox().matches(":disabled")).toBe(false);
      expect(screen.getByText("[Service] Restart=always")).toBeTruthy();
      await fireEvent.click(tab("File"));
      expect((screen.getByRole("textbox", { name: "File" }) as HTMLTextAreaElement).value).toBe(
        "[Container]\nImage=traefik/whoami\n",
      );
    });

    it("saves from the Form tab, and the page stays, holding the version saved", async () => {
      const file = "[Container]\nImage=traefik/whoami:v2\n";
      const update = vi.fn((req: WorkloadsServiceUpdateRequest) => ({ version: req.version === "v1" ? "v2" : "v3" }));
      renderPage(viewOf(container("whoami", "traefik/whoami", [RUNNING])), "#/containers/whoami", {
        fileFromFields: (_req: WorkloadsServiceFileFromFieldsRequest) => ({ file }),
        update,
      });
      await vi.waitFor(() => expect(imageBox().value).toBe("traefik/whoami"));
      await fireEvent.input(imageBox(), { target: { value: "traefik/whoami:v2" } });
      await fireEvent.click(saveButton());
      await vi.waitFor(() => expect(update).toHaveBeenCalledTimes(1));
      expect(update.mock.calls[0]?.[0]).toMatchObject({ name: "whoami", version: "v1" });
      expect(update.mock.calls[0]?.[0].source?.source).toEqual({ case: "file", value: file });
      await vi.waitFor(() => expect(saveButton().disabled).toBe(false));
      expect(location.hash).toBe("#/containers/whoami");
      expect(screen.getByRole("heading", { level: 1, name: "whoami" })).toBeTruthy();
      expect(imageBox().value).toBe("traefik/whoami:v2");
      await fireEvent.click(saveButton());
      await vi.waitFor(() => expect(update).toHaveBeenCalledTimes(2));
      expect(update.mock.calls[1]?.[0].version).toBe("v2");
    });

    it("takes a newer stored version as the view brings it, while the user has changed nothing", async () => {
      const update = vi.fn((_req: WorkloadsServiceUpdateRequest) => ({ version: "v3" }));
      const feed = renderPage(viewOf(container("whoami", "traefik/whoami", [RUNNING])), "#/containers/whoami", { update });
      await vi.waitFor(() => expect(imageBox().value).toBe("traefik/whoami"));
      feed.push(watchMessage(viewOf(container("whoami", "traefik/whoami:v9", [RUNNING], { version: "v2" }))));
      await vi.waitFor(() => expect(imageBox().value).toBe("traefik/whoami:v9"));
      await fireEvent.click(saveButton());
      await vi.waitFor(() => expect(update).toHaveBeenCalledTimes(1));
      expect(update.mock.calls[0]?.[0]).toMatchObject({ name: "whoami", version: "v2" });
      expect(update.mock.calls[0]?.[0].source?.source).toEqual({ case: "file", value: "[Container]\nImage=traefik/whoami:v9\n" });
    });

    it("keeps what it saved while the view still shows the version before", async () => {
      const file = "[Container]\nImage=traefik/whoami:v2\n";
      const feed = renderPage(viewOf(container("whoami", "traefik/whoami", [RUNNING])), "#/containers/whoami", {
        fileFromFields: () => ({ file }),
        update: () => ({ version: "v2" }),
      });
      await vi.waitFor(() => expect(imageBox().value).toBe("traefik/whoami"));
      await fireEvent.input(imageBox(), { target: { value: "traefik/whoami:v2" } });
      await fireEvent.click(saveButton());
      await vi.waitFor(() => expect(saveButton().disabled).toBe(false));
      feed.push(watchMessage(viewOf(container("whoami", "traefik/whoami", [RUNNING, RUNNING]))));
      expect(await screen.findByText("running on 2 of 2 nodes")).toBeTruthy();
      expect(imageBox().value).toBe("traefik/whoami:v2");
    });

    it("says when the container changed since it was opened, and Reload takes the one stored", async () => {
      const update = vi.fn((req: WorkloadsServiceUpdateRequest) => {
        if (req.version === "v1") throw new ConnectError("this container changed since you opened it", Code.Aborted);
        return { version: "v3" };
      });
      const feed = renderPage(viewOf(container("whoami", "traefik/whoami", [RUNNING])), "#/containers/whoami", {
        fileFromFields: () => ({ file: "[Container]\nImage=traefik/whoami:v2\n" }),
        update,
      });
      await vi.waitFor(() => expect(imageBox().value).toBe("traefik/whoami"));
      await fireEvent.input(imageBox(), { target: { value: "traefik/whoami:v2" } });

      // Someone else saves it meanwhile: the view changes, the page's status
      // with it, and the editor keeps what the user is editing.
      const changed = container("whoami", "traefik/whoami:v9", [RUNNING, RUNNING], {
        version: "v2",
        file: "[Container]\nImage=traefik/whoami:v9\n",
      });
      feed.push(watchMessage(viewOf(changed)));
      expect(await screen.findByText("running on 2 of 2 nodes")).toBeTruthy();
      expect(imageBox().value).toBe("traefik/whoami:v2");

      await fireEvent.click(saveButton());
      expect((await screen.findByRole("alert")).textContent).toMatch(/This container changed since you opened it/);
      const req = update.mock.calls[0]?.[0];
      expect(req?.name).toBe("whoami");
      expect(req?.version).toBe("v1");
      expect(req?.source?.source).toEqual({ case: "file", value: "[Container]\nImage=traefik/whoami:v2\n" });

      await fireEvent.click(screen.getByRole("button", { name: "Reload, losing your changes" }));
      expect(imageBox().value).toBe("traefik/whoami:v9");
      expect(screen.queryByText(/This container changed/)).toBeNull();
      await fireEvent.click(saveButton());
      await vi.waitFor(() => expect(update).toHaveBeenCalledTimes(2));
      expect(update.mock.calls[1]?.[0]).toMatchObject({ name: "whoami", version: "v2" });
      expect(update.mock.calls[1]?.[0].source?.source).toEqual({
        case: "file",
        value: "[Container]\nImage=traefik/whoami:v9\n",
      });
      await settled();
      expect(location.hash).toBe("#/containers/whoami");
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

  it("shows a variable set twice and a host port published twice, as a file may have them", async () => {
    const w = container("whoami", "traefik/whoami", [FAILED], {
      fields: create(WorkloadFieldsSchema, {
        image: "traefik/whoami",
        allNodes: true,
        failover: Failover.MOVE,
        ports: [
          { host: 8080, container: 80, protocol: "tcp" },
          { host: 8080, container: 81, protocol: "tcp" },
        ],
        environment: [
          { key: "A", value: "1" },
          { key: "A", value: "2" },
        ],
      }),
    });
    renderPage(viewOf(w));
    await vi.waitFor(() => expect(imageBox().value).toBe("traefik/whoami"));
    const value = (label: string) => (screen.getByLabelText(label) as HTMLInputElement).value;
    expect([value("Port 1 on the node"), value("Port 1 in the container")]).toEqual(["8080", "80"]);
    expect([value("Port 2 on the node"), value("Port 2 in the container")]).toEqual(["8080", "81"]);
    expect([value("Variable 1 name"), value("Variable 1 value")]).toEqual(["A", "1"]);
    expect([value("Variable 2 name"), value("Variable 2 value")]).toEqual(["A", "2"]);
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

  it("goes to the list after a removal without asking about unsaved changes", async () => {
    const confirm = vi.spyOn(window, "confirm").mockReturnValue(false);
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING])), "#/containers/whoami", { remove: () => ({}) });
    await vi.waitFor(() => expect(imageBox().value).toBe(IMAGE));
    await fireEvent.input(imageBox(), { target: { value: "traefik/whoami:v2" } });
    await fireEvent.click(screen.getByRole("button", { name: "Remove…" }));
    await fireEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Remove" }));
    expect(await screen.findByRole("heading", { level: 1, name: "Containers" })).toBeTruthy();
    expect(confirm).not.toHaveBeenCalled();
    confirm.mockRestore();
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
