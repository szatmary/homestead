import { create } from "@bufbuild/protobuf";
import { render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it } from "vitest";
import App from "../App.svelte";
import {
  ClusterSnapshotSchema,
  DoctorCheckSchema,
  NodeSchema,
  type ClusterSnapshot,
  type DoctorCheck,
  type Node,
} from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import {
  eligibleNode,
  fixtureSnapshot,
  fixtureTransport,
  leaderNode,
  snapshotThenHold,
} from "../testing/fixtures";

function renderDoctor(snapshot: ClusterSnapshot = fixtureSnapshot()) {
  location.hash = "#/doctor";
  const transport = fixtureTransport(undefined, {
    nodes: { watch: (_req, ctx) => snapshotThenHold(snapshot, ctx.signal) },
  });
  render(App, { props: { clients: createClients(transport) } });
}

function snapshotOf(...nodes: Node[]): ClusterSnapshot {
  return create(ClusterSnapshotSchema, { nodes, leaderId: leaderNode().id });
}

function withChecks(node: Node, checks: DoctorCheck[]): Node {
  return create(NodeSchema, { ...node, checks });
}

afterEach(() => {
  location.hash = "";
});

describe("Doctor", () => {
  it("puts a node with a failing check first, and shows the fix of each failure", async () => {
    renderDoctor();
    await screen.findByRole("heading", { name: "Doctor" });
    const names = screen.getAllByRole("heading", { level: 2 }).map((h) => h.textContent);
    expect(names).toEqual(["pi-garage", "nuc-office", "pi-attic"]);
    const garage = screen.getByRole("region", { name: "pi-garage" });
    expect(within(garage).getByText("not installed")).toBeTruthy();
    expect(within(garage).getByText("sudo apt install podman").tagName).toBe("CODE");
    expect(within(garage).getByRole("img", { name: "failed" })).toBeTruthy();
    const leader = screen.getByRole("region", { name: "nuc-office" });
    expect(within(leader).getAllByRole("img", { name: "passed" })).toHaveLength(3);
    expect(within(leader).queryByRole("code")).toBeNull();
  });

  it("shows an offline node as offline, with none of its last results", async () => {
    renderDoctor();
    await screen.findByRole("heading", { name: "Doctor" });
    const attic = screen.getByRole("region", { name: "pi-attic" });
    expect(within(attic).getByText(/^offline since /)).toBeTruthy();
    expect(within(attic).queryByText("Podman")).toBeNull();
    expect(within(attic).queryByText("sudo apt install podman")).toBeNull();
  });

  it("shows a note as a note, not as a pass or a failure", async () => {
    const note = create(DoctorCheckSchema, {
      name: "Linux",
      ok: false,
      found: "darwin",
      note: true,
    });
    renderDoctor(snapshotOf(leaderNode(), withChecks(eligibleNode(), [note])));
    await screen.findByRole("heading", { name: "Doctor" });
    const garage = screen.getByRole("region", { name: "pi-garage" });
    expect(within(garage).getByRole("img", { name: "note" })).toBeTruthy();
    expect(within(garage).queryByRole("img", { name: "failed" })).toBeNull();
    expect(within(garage).queryByRole("img", { name: "passed" })).toBeNull();
    // A note is not a problem, so no node comes first for it.
    const names = screen.getAllByRole("heading", { level: 2 }).map((h) => h.textContent);
    expect(names).toEqual(["nuc-office", "pi-garage"]);
  });

  it("says when a connected node has reported no checks yet", async () => {
    renderDoctor(snapshotOf(withChecks(leaderNode(), [])));
    await screen.findByRole("heading", { name: "Doctor" });
    expect(screen.getByText("No results yet.")).toBeTruthy();
  });
});
