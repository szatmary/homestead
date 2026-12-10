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
import { NodeState, Priority } from "../gen/homestead/v1/records_pb";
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
} from "../testing/fixtures";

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

  it("lists the approved nodes, and not the pending one", async () => {
    renderOverview();
    const list = await screen.findByRole("list");
    expect(within(list).getAllByRole("link").map((a) => a.querySelector(".name")?.textContent)).toEqual([
      "nuc-office",
      "pi-attic",
      "pi-garage",
    ]);
    expect(within(list).queryByText(pendingNode().name)).toBeNull();
  });

  it("shows no leader or skew banner when the cluster has a leader and no skew", async () => {
    renderOverview();
    await screen.findByRole("list");
    expect(screen.queryByText(/No leader/)).toBeNull();
    expect(screen.queryByText(/clocks of/)).toBeNull();
  });

  it("shows a banner when there is no leader", async () => {
    renderOverview(create(ClusterSnapshotSchema, { ...fixtureSnapshot(), leaderId: "" }));
    expect(await screen.findByText(/^No leader: changes to the cluster fail/)).toBeTruthy();
  });

  it("shows a banner naming both nodes of a skewed pair", async () => {
    const pair = create(SkewedPairSchema, { nodeAId: LEADER_ID, nodeBId: ELIGIBLE_ID });
    renderOverview(create(ClusterSnapshotSchema, { ...fixtureSnapshot(), skewedPairs: [pair] }));
    const line = await screen.findByText(/more than 10 minutes apart/);
    expect([...line.querySelectorAll("bdi")].map((b) => b.textContent)).toEqual(["nuc-office", "pi-garage"]);
  });

  it("links to the Doctor, and says one problem on one node", async () => {
    renderOverview();
    const link = await screen.findByRole("link", { name: "Doctor: 1 problem on 1 node" });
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
    expect(await screen.findByRole("link", { name: "Doctor: all checks pass" })).toBeTruthy();
  });

  it("does not count the problems of an offline node, which the node list shows", async () => {
    const offline = create(NodeSchema, { ...leaderNode(), connected: false, leader: false });
    const failing = create(DoctorCheckSchema, { name: "Podman", ok: false, found: "not installed", fix: "install it" });
    renderOverview(
      create(ClusterSnapshotSchema, { nodes: [create(NodeSchema, { ...offline, checks: [failing] })], leaderId: "" }),
    );
    expect(await screen.findByRole("link", { name: "Doctor: all checks pass" })).toBeTruthy();
  });

  it("counts the nodes, not the checks, and says problems in the plural", async () => {
    const failing = (name: string) => create(DoctorCheckSchema, { name, ok: false, found: "no", fix: "fix it" });
    const leader = create(NodeSchema, { ...leaderNode(), checks: [failing("Podman"), failing("systemd")] });
    renderOverview(
      create(ClusterSnapshotSchema, { ...fixtureSnapshot(), nodes: [leader, ...fixtureSnapshot().nodes.filter((n) => n.id !== LEADER_ID)] }),
    );
    expect(await screen.findByRole("link", { name: "Doctor: 3 problems on 2 nodes" })).toBeTruthy();
  });
});
