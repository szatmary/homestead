import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "../App.svelte";
import {
  NodesServiceWatchResponseSchema,
  WorkloadFieldsSchema,
  WorkloadSettingSchema,
  type NodesServiceWatchResponse,
  type WorkloadsServiceMoveRequest,
  type WorkloadsView,
} from "../gen/homestead/v1/public_pb";
import { Failover, WorkloadState } from "../gen/homestead/v1/records_pb";
import { createClients } from "../lib/api";
import { Feed } from "../testing/feed";
import {
  ELIGIBLE_ID,
  fixtureSnapshot,
  fixtureTransport,
  REMOVED_ID,
  UNKNOWN_ID,
  viewThenHold,
  type FixtureOverrides,
} from "../testing/fixtures";
import { container, copiesOf, NOT_READ, onNode, secondsAgo, secondsAhead, viewOf } from "../testing/workloads";

const { RUNNING, FAILED, BLOCKED, STARTING, STOPPED, NO_REPORT, OFFLINE } = WorkloadState;

const IMAGE = "docker.io/traefik/whoami:v1.10";

// Shows the page at hash, with view as the only Watch message (none when
// undefined), and workloads answering its other calls.
function renderPage(
  view: WorkloadsView | undefined,
  hash = "#/workloads/whoami",
  workloads: FixtureOverrides["workloads"] = {},
) {
  location.hash = hash;
  const transport = fixtureTransport(undefined, {
    workloads: {
      watch: (_req, ctx) => (view === undefined ? new Promise<never>(() => {}) as never : viewThenHold(view, ctx.signal)),
      ...workloads,
    },
  });
  render(App, { props: { clients: createClients(transport) } });
}

function rowOf(node: string): HTMLElement {
  return within(screen.getByRole("table")).getByRole("row", { name: new RegExp(`^${node}\\b`) });
}

// What the definition's Form tab gives for the term: its text, or the text
// of each of its lines when it has several.
function defined(term: string): string | undefined | (string | null)[] {
  const dd = screen.getByText(term, { selector: "dt" }).nextElementSibling;
  if (dd === null) throw new Error(`the term ${term} has nothing beside it`);
  if (dd.children.length > 0) return [...dd.children].map((line) => line.textContent);
  return dd.textContent?.trim();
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
    const edit = screen.getByRole("link", { name: "Edit" }) as HTMLAnchorElement;
    expect(edit.getAttribute("href")).toBe("#/workloads/whoami/edit");
  });

  it("heads a container on every node with how many of its nodes run it", async () => {
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING, RUNNING, RUNNING, RUNNING, RUNNING, RUNNING])));
    expect(await screen.findByText("running on 6 of 6 nodes")).toBeTruthy();
  });

  it("has one row for each assigned node, in the assignment's order, and below them each node it does not run on, with the leader's reason", async () => {
    const w = container("whoami", IMAGE, [], {
      fields: copiesOf(IMAGE, 3),
      nodes: [onNode(2, RUNNING), onNode(1, FAILED)],
      unplaced: [
        { nodeId: "id-3", nodeName: "node-3", reason: "can't run here: the image has no linux/arm64 build" },
        { nodeId: "id-4", nodeName: "node-4", reason: "offline" },
      ],
    });
    renderPage(viewOf(w));
    const table = await screen.findByRole("table");
    const [, ...rows] = within(table).getAllByRole("row");
    expect(rows.map((r) => within(r).getAllByRole("cell")[0]?.textContent)).toEqual(["node-2", "node-1"]);
    expect(screen.getByText("running 1 of 3 copies")).toBeTruthy();
    expect(screen.getByRole("heading", { name: "Not running on" })).toBeTruthy();
    expect(screen.getByText("node-3").closest("dt")?.nextElementSibling?.textContent).toBe(
      "can't run here: the image has no linux/arm64 build",
    );
    expect(screen.getByText("node-4").closest("dt")?.nextElementSibling?.textContent).toBe("offline");
    expect(screen.queryByText("reading the image's platforms")).toBeNull();
  });

  it("lists no other nodes when the leader gives none a reason", async () => {
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING], { fields: copiesOf(IMAGE, 1) })));
    await screen.findByRole("table");
    expect(screen.queryByRole("heading", { name: "Not running on" })).toBeNull();
    expect(screen.queryByText("a node in this container's list was removed")).toBeNull();
  });

  it("shows the image's platforms under the image", async () => {
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING])));
    expect(await screen.findByText("linux/amd64")).toBeTruthy();
    expect(screen.getByText("linux/arm64/v8")).toBeTruthy();
    expect(screen.getAllByText(/^linux\//)).toHaveLength(2);
  });

  it("says it is reading the image's platforms, not that it can't run, until they are read", async () => {
    renderPage(viewOf(container("whoami", IMAGE, [], { fields: copiesOf(IMAGE, 2), ...NOT_READ })));
    expect(await screen.findByText("running 0 of 2 copies")).toBeTruthy();
    expect(screen.getByText("reading the image's platforms")).toBeTruthy();
    expect(screen.queryByText("Platforms")).toBeNull();
    expect(screen.queryByRole("heading", { name: "Not running on" })).toBeNull();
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

  it("says a node in its list was removed", async () => {
    const fields = create(WorkloadFieldsSchema, {
      image: IMAGE,
      copies: 1,
      failover: Failover.MOVE,
      nodes: [ELIGIBLE_ID, REMOVED_ID],
    });
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING], { fields, removedNodes: [REMOVED_ID] })));
    expect(await screen.findByText("a node in this container's list was removed")).toBeTruthy();
  });

  it("shows where it runs on the read-only Form tab: the copies, its node list by name, and what a copy does when its node goes away", async () => {
    const fields = create(WorkloadFieldsSchema, {
      image: IMAGE,
      copies: 2,
      failover: Failover.STAY,
      nodes: [ELIGIBLE_ID, REMOVED_ID],
    });
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING], { fields, removedNodes: [REMOVED_ID] })));
    await screen.findByRole("table");
    expect(defined("Copies")).toBe("2");
    expect(defined("Only on these nodes")).toEqual(["pi-garage", "removed node 5e0c93d1…"]);
    expect(defined("If its node goes away")).toBe("wait for it");
  });

  it("calls a node of its list removed only where the leader found it removed, and gives an ID it cannot name by its start", async () => {
    const fields = create(WorkloadFieldsSchema, {
      image: IMAGE,
      copies: 1,
      failover: Failover.MOVE,
      nodes: [UNKNOWN_ID, REMOVED_ID],
    });
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING], { fields, removedNodes: [REMOVED_ID] })));
    await screen.findByRole("table");
    expect(defined("Only on these nodes")).toEqual(["node 0a1b2c3d…", "removed node 5e0c93d1…"]);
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
    location.hash = "#/workloads/whoami";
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
    expect(defined("Only on these nodes")).toEqual(["pi-garage", "removed node 5e0c93d1…"]);
  });

  it("shows a container on every node, on any node, on the read-only Form tab", async () => {
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING])));
    await screen.findByRole("table");
    expect(defined("Copies")).toBe("every node");
    expect(defined("Only on these nodes")).toBe("any node");
    expect(screen.queryByText("If its node goes away", { selector: "dt" })).toBeNull();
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
      renderPage(viewOf(waiting()), "#/workloads/db", { move });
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
      renderPage(viewOf(waiting()), "#/workloads/db", {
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
      renderPage(viewOf(w), "#/workloads/web");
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

  it("links each published port of a running node by its hostname", async () => {
    const w = container("whoami", "traefik/whoami", [RUNNING, STOPPED], { openPorts: [8080, 9090] });
    renderPage(viewOf(w));
    await screen.findByRole("table");
    const links = within(rowOf("node-1")).getAllByRole("link") as HTMLAnchorElement[];
    expect(links.map((a) => a.getAttribute("href"))).toEqual([
      "http://node-1.local:8080/",
      "http://node-1.local:9090/",
    ]);
    expect(within(rowOf("node-2")).queryAllByRole("link")).toHaveLength(0);
  });

  it("links a blocked row to the Doctor", async () => {
    renderPage(viewOf(container("whoami", "traefik/whoami", [BLOCKED])));
    await screen.findByRole("table");
    const link = within(rowOf("node-1")).getByRole("link", { name: "blocked" }) as HTMLAnchorElement;
    expect(link.getAttribute("href")).toBe("#/doctor");
  });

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

  it("shows the definition on read-only Form and File tabs, the form listing the file-only settings", async () => {
    const w = container("whoami", "traefik/whoami", [RUNNING], {
      fileOnly: [create(WorkloadSettingSchema, { line: 4, section: "Service", key: "Restart", value: "always" })],
    });
    renderPage(viewOf(w));
    await screen.findByRole("table");
    expect(screen.getByRole("tab", { name: "Form" }).getAttribute("aria-selected")).toBe("true");
    expect(screen.getByText("Restart=always")).toBeTruthy();
    await fireEvent.click(screen.getByRole("tab", { name: "File" }));
    expect(screen.getByText(/Image=traefik\/whoami/)).toBeTruthy();
    expect(screen.queryByText("Restart=always")).toBeNull();
  });

  it("shows a variable set twice and a host port published twice, as a file may have them", async () => {
    const w = container("whoami", "traefik/whoami", [FAILED], {
      fields: create(WorkloadFieldsSchema, {
        image: "traefik/whoami",
        allNodes: true, failover: Failover.MOVE,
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
    await screen.findByRole("table");
    expect(screen.getByText("8080 → 80/tcp")).toBeTruthy();
    expect(screen.getByText("8080 → 81/tcp")).toBeTruthy();
    expect(screen.getByText("A=1")).toBeTruthy();
    expect(screen.getByText("A=2")).toBeTruthy();
  });

  it("shows its paired storage: the paths, then the node that keeps them", async () => {
    const fields = create(WorkloadFieldsSchema, {
      image: IMAGE,
      copies: 1,
      failover: Failover.MOVE,
      pairedPaths: ["/data", "/data/db"],
      pairedNode: ELIGIBLE_ID,
    });
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING], { fields })));
    await screen.findByRole("table");
    expect(defined("Storage")).toEqual(["/data, /data/db on pi-garage"]);
  });

  it("shows no storage row without paired storage", async () => {
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING])));
    await screen.findByRole("table");
    expect(screen.queryByText("Storage", { selector: "dt" })).toBeNull();
  });

  it("calls a storage node it cannot name by its start, as a removed node is", async () => {
    const fields = create(WorkloadFieldsSchema, {
      image: IMAGE,
      copies: 1,
      failover: Failover.MOVE,
      pairedPaths: ["/data"],
      pairedNode: REMOVED_ID,
    });
    renderPage(viewOf(container("whoami", IMAGE, [RUNNING], { fields, removedNodes: [REMOVED_ID] })));
    await screen.findByRole("table");
    expect(defined("Storage")).toEqual(["/data on removed node 5e0c93d1…"]);
  });

  it("confirms a removal, naming the container and its nodes, then calls Remove and goes to the list", async () => {
    const remove = vi.fn((_req: { name: string }) => ({}));
    renderPage(viewOf(container("whoami", "traefik/whoami", [RUNNING, RUNNING, FAILED, BLOCKED])), "#/workloads/whoami", {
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
    await vi.waitFor(() => expect(location.hash).toBe("#/workloads"));
  });

  it("shows a failed Remove's error in the dialog and stays", async () => {
    renderPage(viewOf(container("whoami", "traefik/whoami", [RUNNING])), "#/workloads/whoami", {
      remove: () => {
        throw new ConnectError("no such thing", Code.NotFound);
      },
    });
    await screen.findByRole("table");
    await fireEvent.click(screen.getByRole("button", { name: "Remove…" }));
    const dialog = await screen.findByRole("dialog");
    await fireEvent.click(within(dialog).getByRole("button", { name: "Remove" }));
    expect((await within(dialog).findByRole("alert")).textContent).toMatch(/no such thing/);
    expect(location.hash).toBe("#/workloads/whoami");
  });

  it("says there is no such container once the view has arrived", async () => {
    renderPage(viewOf(container("hello", "busybox", [RUNNING])), "#/workloads/ghost");
    expect(await screen.findByText("No container called ghost")).toBeTruthy();
  });

  it("shows loading before the view arrives", async () => {
    renderPage(undefined, "#/workloads/ghost");
    expect(await screen.findByText("Loading…")).toBeTruthy();
    expect(screen.queryByText(/No container called/)).toBeNull();
  });
});
