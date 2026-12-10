import { fireEvent, render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "../App.svelte";
import { WorkloadFieldsSchema, WorkloadSettingSchema, type WorkloadsView } from "../gen/homestead/v1/public_pb";
import { WorkloadPlacement, WorkloadState } from "../gen/homestead/v1/records_pb";
import { createClients } from "../lib/api";
import { create } from "@bufbuild/protobuf";
import { fixtureTransport, viewThenHold } from "../testing/fixtures";
import { container, onNode, secondsAgo, secondsAhead, viewOf } from "../testing/workloads";

const { RUNNING, FAILED, BLOCKED, STARTING, STOPPED, NO_REPORT, OFFLINE } = WorkloadState;

function renderPage(
  view: WorkloadsView | undefined,
  hash = "#/workloads/whoami",
  remove: (req: { name: string }) => object = () => ({}),
) {
  location.hash = hash;
  const transport = fixtureTransport(undefined, {
    workloads: {
      watch: (_req, ctx) => (view === undefined ? new Promise<never>(() => {}) as never : viewThenHold(view, ctx.signal)),
      remove,
    },
  });
  render(App, { props: { clients: createClients(transport) } });
}

function rowOf(node: string): HTMLElement {
  return within(screen.getByRole("table")).getByRole("row", { name: new RegExp(`^${node}\\b`) });
}

afterEach(() => {
  location.hash = "";
});

describe("Workload", () => {
  it("heads the page with the name, image, placement and how many nodes run it", async () => {
    renderPage(viewOf(container("whoami", "traefik/whoami:v1.10", [RUNNING, RUNNING, FAILED])));
    expect(await screen.findByRole("heading", { level: 1, name: "whoami" })).toBeTruthy();
    expect(screen.getAllByText("traefik/whoami:v1.10").length).toBeGreaterThan(0);
    expect(screen.getByText("One copy on every node with Podman")).toBeTruthy();
    expect(screen.getByText("running on 2 of 3 nodes")).toBeTruthy();
    const edit = screen.getByRole("link", { name: "Edit" }) as HTMLAnchorElement;
    expect(edit.getAttribute("href")).toBe("#/workloads/whoami/edit");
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
        placement: WorkloadPlacement.EVERY_NODE,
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

  it("confirms a removal, naming the container and its nodes, then calls Remove and goes to the list", async () => {
    const remove = vi.fn((_req: { name: string }) => ({}));
    renderPage(viewOf(container("whoami", "traefik/whoami", [RUNNING, RUNNING, FAILED, BLOCKED])), "#/workloads/whoami", remove);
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
    const { Code, ConnectError } = await import("@connectrpc/connect");
    renderPage(
      viewOf(container("whoami", "traefik/whoami", [RUNNING])),
      "#/workloads/whoami",
      () => {
        throw new ConnectError("no such thing", Code.NotFound);
      },
    );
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
