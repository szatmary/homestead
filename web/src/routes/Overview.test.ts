import { create } from "@bufbuild/protobuf";
import { fireEvent, render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  ClusterSnapshotSchema,
  DoctorCheckSchema,
  NodeSchema,
  NodesServiceWatchResponseSchema,
  SkewedPairSchema,
  type ClusterSnapshot,
} from "../gen/homestead/v1/public_pb";
import { NodeState, Priority, WorkloadState } from "../gen/homestead/v1/records_pb";
import App from "../App.svelte";
import { createClients } from "../lib/api";
import { held } from "../testing/dialog";
import {
  ELIGIBLE_ID,
  fixtureSnapshot,
  fixtureTransport,
  leaderNode,
  LEADER_ID,
  pendingNode,
  snapshotThenHold,
  viewThenHold,
  WORKER_ID,
} from "../testing/fixtures";
import { container, viewOf } from "../testing/workloads";

function renderOverview(snapshot: ClusterSnapshot = fixtureSnapshot()) {
  const transport = fixtureTransport(undefined, {
    nodes: { watch: (_req, ctx) => snapshotThenHold(snapshot, ctx.signal) },
  });
  render(App, { props: { clients: createClients(transport) } });
}

afterEach(() => {
  location.hash = "";
});

describe("Overview", () => {
  it("shows a banner per pending node with its name and code, whose Review opens the Approve dialog", async () => {
    renderOverview();
    const banner = (await screen.findByText(/Waiting for approval/)).closest(".banner");
    if (!(banner instanceof HTMLElement)) throw new Error("no banner");
    expect(within(banner).getByText("mac-studio").tagName).toBe("BDI");
    expect(within(banner).getByText("482913")).toBeTruthy();
    await fireEvent.click(within(banner).getByRole("button", { name: "Review mac-studio" }));
    expect(screen.getByRole("dialog", { name: "Approve mac-studio?" })).toBeTruthy();
  });

  it("keeps the Approve dialog until its call answers, though Watch shows the node approved first", async () => {
    const approvedFirst = held<void>();
    const answer = held<object>();
    const approved = create(NodeSchema, {
      ...pendingNode(),
      state: NodeState.APPROVED,
      priority: Priority.NORMAL,
      joinCode: "",
      defaultPriority: Priority.UNSPECIFIED,
    });
    const transport = fixtureTransport(undefined, {
      nodes: {
        async *watch(_req, ctx) {
          yield create(NodesServiceWatchResponseSchema, { event: { case: "snapshot", value: fixtureSnapshot() } });
          await approvedFirst.promise;
          yield create(NodesServiceWatchResponseSchema, { event: { case: "node", value: approved } });
          await new Promise((resolve) => ctx.signal.addEventListener("abort", resolve, { once: true }));
        },
        approve: () => answer.promise,
      },
    });
    render(App, { props: { clients: createClients(transport) } });
    await fireEvent.click(await screen.findByRole("button", { name: "Review mac-studio" }));
    await fireEvent.click(screen.getByRole("button", { name: "Approve" }));

    approvedFirst.resolve();
    await vi.waitFor(() => expect(screen.queryByText(/Waiting for approval/)).toBeNull());
    expect(screen.getByRole("dialog", { name: "Approve mac-studio?" })).toBeTruthy();

    answer.resolve({});
    await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("lists no nodes and has no settings", async () => {
    renderOverview();
    await screen.findByRole("heading", { name: "Needs attention" });
    expect(screen.queryAllByRole("checkbox")).toEqual([]);
    expect(screen.queryByText("Store CA")).toBeNull();
    expect(screen.queryByRole("heading", { name: "Nodes" })).toBeNull();
  });

  it("lists each thing that needs attention, as a link to where it is", async () => {
    renderOverview();
    const section = await screen.findByRole("region", { name: "Needs attention" });
    const links = within(section).getAllByRole("link");
    expect(links.map((a) => [a.textContent, a.getAttribute("href")])).toEqual([
      ["pi-attic is offline since 09:14", `#/nodes/${WORKER_ID}`],
      ["pi-garage is missing the data key", `#/nodes/${ELIGIBLE_ID}`],
      ["pi-garage has 1 Doctor problem", "#/doctor"],
    ]);
    expect(within(links[0] as HTMLElement).getByText("pi-attic").tagName).toBe("BDI");
  });

  it("says when nothing needs attention", async () => {
    renderOverview(create(ClusterSnapshotSchema, { nodes: [leaderNode()], leaderId: LEADER_ID }));
    expect(await screen.findByText("Nothing needs attention.")).toBeTruthy();
  });

  it("doesn't say nothing needs attention before the containers arrive", async () => {
    const transport = fixtureTransport(undefined, {
      nodes: {
        watch: (_req, ctx) =>
          snapshotThenHold(create(ClusterSnapshotSchema, { nodes: [leaderNode()], leaderId: LEADER_ID }), ctx.signal),
      },
      workloads: {
        async *watch(_req, ctx) {
          await new Promise((resolve) => ctx.signal.addEventListener("abort", resolve, { once: true }));
        },
      },
    });
    render(App, { props: { clients: createClients(transport) } });
    const section = await screen.findByRole("region", { name: "Needs attention" });
    expect(within(section).getByText("Loading the containers…")).toBeTruthy();
    expect(screen.queryByText("Nothing needs attention.")).toBeNull();
  });

  it("says no container needs attention when none does", async () => {
    const transport = fixtureTransport(undefined, {
      workloads: {
        watch: (_req, ctx) => viewThenHold(viewOf(container("web", "nginx", [WorkloadState.RUNNING])), ctx.signal),
      },
    });
    render(App, { props: { clients: createClients(transport) } });
    const cluster = await screen.findByRole("region", { name: "Cluster" });
    await vi.waitFor(() =>
      expect(within(cluster).getByRole("link", { name: /^Containers/ }).textContent?.replace(/\s+/g, " ").trim()).toBe(
        "Containers 1 none need attention",
      ),
    );
  });

  it("lists a container that failed, and counts it on the Containers figure", async () => {
    const transport = fixtureTransport(undefined, {
      workloads: {
        watch: (_req, ctx) =>
          viewThenHold(
            viewOf(
              container("adsb", "adsb", [WorkloadState.FAILED]),
              container("web", "nginx", [WorkloadState.RUNNING]),
            ),
            ctx.signal,
          ),
      },
    });
    render(App, { props: { clients: createClients(transport) } });
    const line = await screen.findByRole("link", { name: "adsb failed on node-1" });
    expect(line.getAttribute("href")).toBe("#/containers/adsb");
    const figure = within(screen.getByRole("region", { name: "Cluster" })).getByRole("link", { name: /^Containers/ });
    expect(figure.getAttribute("href")).toBe("#/containers");
    expect(figure.textContent?.replace(/\s+/g, " ").trim()).toBe("Containers 2 1 needs attention");
  });

  it("shows the nodes online, and the leader as a link to its page", async () => {
    renderOverview();
    const cluster = await screen.findByRole("region", { name: "Cluster" });
    const nodes = within(cluster).getByRole("link", { name: /^Nodes/ });
    expect(nodes.textContent?.replace(/\s+/g, " ").trim()).toBe("Nodes 2 of 3 online");
    expect(nodes.getAttribute("href")).toBe("#/nodes");
    expect(within(cluster).getByRole("link", { name: /^Leader/ }).getAttribute("href")).toBe(`#/nodes/${LEADER_ID}`);
  });

  it("shows the cores and memory of the connected nodes, the fullest disk and each GPU", async () => {
    renderOverview();
    const text = (await screen.findByText(/of 12 cores$/)).textContent;
    expect(text).toMatch(/^\d+% of 12 cores$/);
    expect(screen.getByText(/of 24G$/).textContent).toMatch(/^\d+(\.\d)?G of 24G$/);
    const figure = (label: string) => screen.getByText(label).nextElementSibling?.textContent?.replace(/\s+/g, " ").trim();
    expect(figure("Fullest disk")).toBe("67%, / on pi-garage");
    expect(figure("GPU")).toMatch(/^\d+% on nuc-office$/);
  });

  it("shows no leader or skew banner when the cluster has a leader and no skew", async () => {
    renderOverview();
    await screen.findByRole("heading", { name: "Needs attention" });
    expect(screen.queryByText(/No leader/)).toBeNull();
    expect(screen.queryByText(/Clocks of/)).toBeNull();
  });

  it("shows a banner when there is no leader, and the Leader figure says none", async () => {
    renderOverview(create(ClusterSnapshotSchema, { ...fixtureSnapshot(), leaderId: "" }));
    expect(await screen.findByText(/^No leader: changes to the cluster fail/)).toBeTruthy();
    expect(screen.queryByRole("link", { name: /^Leader/ })).toBeNull();
    expect(screen.getByText("none")).toBeTruthy();
  });

  it("shows a banner naming both nodes of a skewed pair", async () => {
    const pair = create(SkewedPairSchema, { nodeAId: LEADER_ID, nodeBId: ELIGIBLE_ID });
    renderOverview(create(ClusterSnapshotSchema, { ...fixtureSnapshot(), skewedPairs: [pair] }));
    const line = await screen.findByText(/more than 10 minutes apart/);
    expect([...line.querySelectorAll("bdi")].map((b) => b.textContent)).toEqual(["nuc-office", "pi-garage"]);
  });

  it("links to the Doctor, and says one problem on one node", async () => {
    renderOverview();
    const link = await screen.findByRole("link", { name: /^Doctor\s*1 problem on 1 node$/ });
    expect(link.getAttribute("href")).toBe("#/doctor");
  });

  it("says when every check passes, and a note is not a problem", async () => {
    const note = create(DoctorCheckSchema, {
      name: "Linux",
      ok: false,
      found: "darwin",
      fix: "containers run on Linux nodes only, for now",
      note: true,
    });
    const leader = create(NodeSchema, { ...leaderNode(), checks: [...leaderNode().checks, note] });
    renderOverview(create(ClusterSnapshotSchema, { nodes: [leader], leaderId: LEADER_ID }));
    expect(await screen.findByRole("link", { name: /^Doctor\s*all checks pass$/ })).toBeTruthy();
  });

  it("does not count the problems of an offline node, which its own line shows", async () => {
    const offline = create(NodeSchema, { ...leaderNode(), connected: false, leader: false });
    const failing = create(DoctorCheckSchema, { name: "Podman", ok: false, found: "not installed", fix: "install it" });
    renderOverview(
      create(ClusterSnapshotSchema, { nodes: [create(NodeSchema, { ...offline, checks: [failing] })], leaderId: "" }),
    );
    expect(await screen.findByRole("link", { name: /^Doctor\s*all checks pass$/ })).toBeTruthy();
  });

  it("counts the nodes, not the checks, and says problems in the plural", async () => {
    const failing = (name: string) => create(DoctorCheckSchema, { name, ok: false, found: "no", fix: "fix it" });
    const leader = create(NodeSchema, { ...leaderNode(), checks: [failing("Podman"), failing("systemd")] });
    renderOverview(
      create(ClusterSnapshotSchema, { ...fixtureSnapshot(), nodes: [leader, ...fixtureSnapshot().nodes.filter((n) => n.id !== LEADER_ID)] }),
    );
    expect(await screen.findByRole("link", { name: /^Doctor\s*3 problems on 2 nodes$/ })).toBeTruthy();
  });
});
