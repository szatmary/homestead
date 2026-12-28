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
  it("shows one row per container with its image, a dot per assigned node and how many of its copies run", async () => {
    renderList(
      viewOf(
        container("hello", "busybox:1.37", [RUNNING, RUNNING, RUNNING, RUNNING, RUNNING, RUNNING, BLOCKED]),
        container("whoami", "traefik/whoami", [RUNNING, RUNNING], { fields: copiesOf("traefik/whoami", 2) }),
        container("web", "nginx", [RUNNING, FAILED], { fields: copiesOf("nginx", 3) }),
      ),
    );
    expect((await screen.findByRole("link", { name: "hello" })).getAttribute("href")).toBe("#/containers/hello");
    const hello = await rowOf(/^hello$/);
    expect(within(hello).getByText("busybox:1.37")).toBeTruthy();
    expect(within(hello).getAllByRole("img")).toHaveLength(7);
    expect(within(hello).getByText("running on 6 of 7 nodes")).toBeTruthy();
    const whoami = await rowOf(/^whoami$/);
    expect(within(whoami).getAllByRole("img")).toHaveLength(2);
    expect(within(whoami).getByText("running 2 of 2 copies")).toBeTruthy();
    const web = await rowOf(/^web$/);
    expect(within(web).getByText("running 1 of 3 copies")).toBeTruthy();
  });

  it("names a container's group on its row", async () => {
    const fields = create(WorkloadFieldsSchema, { image: "nginx", copies: 1, failover: Failover.MOVE, group: "apps" });
    renderList(viewOf(container("web", "nginx", [RUNNING], { fields })));
    expect(within(await rowOf(/^web$/)).getByText("apps")).toBeTruthy();
  });

  it("titles each dot with its node and state", async () => {
    renderList(viewOf(container("hello", "busybox:1.37", [RUNNING, BLOCKED])));
    const row = await rowOf(/^hello$/);
    expect(within(row).getAllByRole("img").map((d) => d.getAttribute("title"))).toEqual([
      "node-1: running",
      "node-2: blocked",
    ]);
  });

  it("notes the failed and the blocked nodes, and nothing when there are none", async () => {
    renderList(
      viewOf(
        container("hello", "busybox:1.37", [RUNNING, BLOCKED]),
        container("whoami", "traefik/whoami", [RUNNING, FAILED]),
        container("both", "busybox:1.37", [FAILED, BLOCKED, BLOCKED]),
        container("fine", "busybox:1.37", [RUNNING, RUNNING]),
      ),
    );
    const row = (name: string) => rowOf(new RegExp(`^${name}$`));
    expect(within(await row("hello")).getByText("1 can't run")).toBeTruthy();
    expect(within(await row("whoami")).getByText("1 failed")).toBeTruthy();
    expect(within(await row("both")).getByText("1 failed, 2 can't run")).toBeTruthy();
    expect(within(await row("fine")).queryByText(/failed|can't run/)).toBeNull();
  });

  it("names the nodes a container is on, each linking to its page and to its web pages there", async () => {
    const link = (port: number) => ({ url: `http://node-1.local:${port}/`, label: `:${port}` });
    renderList(
      viewOf(
        container("web", "nginx", [], {
          nodes: [onNode(1, RUNNING, { links: [link(80), link(9090)] }), onNode(2, FAILED)],
        }),
        container("off", "nginx", [STOPPED], { stopped: true }),
        container("nowhere", "nginx", [], {
          fields: copiesOf("nginx", 1),
          unplaced: [{ nodeId: "id-1", nodeName: "node-1", reason: "port 80 is taken" }],
        }),
      ),
    );
    const links = within(await rowOf(/^web$/)).getAllByRole("link") as HTMLAnchorElement[];
    expect(links.map((a) => [a.textContent, a.getAttribute("href")])).toEqual([
      ["web", "#/containers/web"],
      ["node-1", "#/nodes/id-1"],
      [":80", "http://node-1.local:80/"],
      [":9090", "http://node-1.local:9090/"],
      ["node-2", "#/nodes/id-2"],
    ]);
    expect(within(await rowOf(/^off$/)).getAllByRole("link")).toHaveLength(1);
    expect(within(await rowOf(/^nowhere$/)).getByText("port 80 is taken")).toBeTruthy();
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
