import { create } from "@bufbuild/protobuf";
import { render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it } from "vitest";
import App from "../App.svelte";
import { Failover, WorkloadState } from "../gen/homestead/v1/records_pb";
import { createClients } from "../lib/api";
import { Feed } from "../testing/feed";
import { fixtureTransport, viewThenHold } from "../testing/fixtures";
import { container, copiesOf, onNode, viewOf } from "../testing/workloads";
import {
  WorkloadFieldsSchema,
  WorkloadsServiceWatchResponseSchema,
  type WorkloadsServiceWatchResponse,
  type WorkloadsView,
} from "../gen/homestead/v1/public_pb";

const { RUNNING, FAILED, BLOCKED, STOPPED } = WorkloadState;

// The row of the container whose name matches.
async function rowOf(name: RegExp): Promise<HTMLElement> {
  const item = (await screen.findByRole("link", { name })).closest("li");
  if (item === null) throw new Error(`no row ${name}`);
  return item;
}

function renderList(view: WorkloadsView) {
  location.hash = "#/containers";
  const transport = fixtureTransport(undefined, {
    workloads: { watch: (_req, ctx) => viewThenHold(view, ctx.signal) },
  });
  render(App, { props: { clients: createClients(transport) } });
}

afterEach(() => {
  location.hash = "";
});

describe("Containers", () => {
  // The names, states and links under each host's heading.
  async function hosts(): Promise<Record<string, string[]>> {
    await screen.findAllByRole("heading", { level: 2 });
    return Object.fromEntries(
      screen.getAllByRole("region").map((r) => [
        within(r).getByRole("heading", { level: 2 }).textContent,
        within(r)
          .getAllByRole("listitem")
          .map((l) => `${within(l).getAllByRole("link")[0]?.textContent} ${l.querySelector(".state")?.textContent?.trim()}`),
      ]),
    );
  }

  it("groups the containers by host, each with its image and its state there", async () => {
    renderList(
      viewOf(
        container("hello", "busybox:1.37", [RUNNING, BLOCKED]),
        container("web", "nginx", [], { nodes: [onNode(2, FAILED)] }),
        container("zoo", "nginx", [], { nodes: [onNode(1, RUNNING)] }),
      ),
    );
    expect(await hosts()).toEqual({ "node-1": ["hello running", "zoo running"], "node-2": ["hello blocked", "web failed"] });
    expect(screen.getByRole("link", { name: "node-2" }).getAttribute("href")).toBe("#/nodes/id-2");
    expect(screen.getByRole("link", { name: "web" }).getAttribute("href")).toBe("#/containers/web");
    expect(screen.getAllByText("busybox:1.37")).toHaveLength(2);
  });

  it("lists last a container with a copy no host takes, and why, and keeps a stopped one under its host", async () => {
    const unplaced = [{ nodeId: "id-9", nodeName: "node-9", reason: "port 80 is taken" }];
    renderList(
      viewOf(
        container("half", "nginx", [RUNNING], { fields: copiesOf("nginx", 2), unplaced }),
        container("nowhere", "nginx", [], { fields: copiesOf("nginx", 1), unplaced }),
        container("off", "nginx", [STOPPED], { stopped: true }),
      ),
    );
    expect(await hosts()).toEqual({
      "node-1": ["half running", "off stopped"],
      "Not placed": ["half running 1 of 2 copiesport 80 is taken", "nowhere running 0 of 1 copyport 80 is taken"],
    });
  });

  it("names a container's group on its row", async () => {
    const fields = create(WorkloadFieldsSchema, { image: "nginx", copies: 1, failover: Failover.MOVE, group: "apps" });
    renderList(viewOf(container("web", "nginx", [RUNNING], { fields })));
    expect(within(await rowOf(/^web$/)).getByText("apps")).toBeTruthy();
  });

  it("lists a container short of a copy for which there is no reason", async () => {
    renderList(viewOf(container("web", "nginx", [RUNNING, RUNNING], { fields: copiesOf("nginx", 3) })));
    expect((await hosts())["Not placed"]).toEqual(["web running 2 of 3 copies"]);
  });

  it("links to the web pages a container serves on each host", async () => {
    const link = (port: number) => ({ url: `http://node-1.local:${port}/`, label: `:${port}` });
    renderList(viewOf(container("web", "nginx", [], { nodes: [onNode(1, RUNNING, { links: [link(80), link(9090)] })] })));
    const links = within(await rowOf(/^web$/)).getAllByRole("link");
    expect(links.map((a) => [a.textContent, a.getAttribute("href")])).toEqual([
      ["web", "#/containers/web"],
      [":80", "http://node-1.local:80/"],
      [":9090", "http://node-1.local:9090/"],
    ]);
  });

  it("links the New container button to the editor", async () => {
    renderList(viewOf());
    const button = (await screen.findByRole("link", { name: "New container" })) as HTMLAnchorElement;
    expect(button.getAttribute("href")).toBe("#/containers/new");
  });

  it("says live updates of containers are paused while the stream is down, not before the first view", async () => {
    location.hash = "#/containers";
    const feed = new Feed<WorkloadsServiceWatchResponse>();
    const transport = fixtureTransport(undefined, { workloads: { watch: (_req, ctx) => feed.serve(ctx.signal) } });
    render(App, { props: { clients: createClients(transport) } });
    expect(await screen.findByText("Loading…")).toBeTruthy();
    expect(screen.queryByText(/containers paused/)).toBeNull();
    feed.push(create(WorkloadsServiceWatchResponseSchema, { view: viewOf(container("hello", "busybox", [RUNNING])) }));
    await screen.findByRole("link", { name: /hello/ });
    expect(screen.queryByText(/containers paused/)).toBeNull();
    feed.end();
    expect(await screen.findByText("Live updates of containers paused; reconnecting…")).toBeTruthy();
    expect(screen.getByRole("link", { name: /hello/ })).toBeTruthy();
  });

  it("says so when there are no containers", async () => {
    renderList(viewOf());
    expect(await screen.findByText("No containers yet.")).toBeTruthy();
  });

  it("shows the Containers nav item between Nodes and Images", async () => {
    renderList(viewOf());
    const nav = await screen.findByRole("navigation", { name: "Areas" });
    expect(within(nav).getAllByRole("link").map((a) => a.textContent)).toEqual([
      "Overview",
      "Nodes",
      "Containers",
      "Images",
      "Storage",
      "Doctor",
      "Settings",
    ]);
    expect(within(nav).getByRole("link", { name: "Containers" }).getAttribute("aria-current")).toBe("page");
  });
});
