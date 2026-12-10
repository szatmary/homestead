import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "../App.svelte";
import { NodesServiceWatchResponseSchema, type NodesServiceUpdateRequest } from "../gen/homestead/v1/public_pb";
import { Priority } from "../gen/homestead/v1/records_pb";
import { createClients } from "../lib/api";
import { nodeHref } from "../lib/route";
import { held } from "../testing/dialog";
import {
  fixtureSnapshot,
  fixtureTransport,
  LEADER_ID,
  LEADER_VERSION,
  PENDING_ID,
  snapshotThenHold,
  WORKER_ID,
  type FixtureOverrides,
} from "../testing/fixtures";

async function renderNode(id: string, overrides: FixtureOverrides = {}): Promise<void> {
  location.hash = nodeHref(id);
  render(App, { props: { clients: createClients(fixtureTransport(undefined, overrides)) } });
  await screen.findByRole("banner");
}

afterEach(() => {
  location.hash = "";
});

describe("NodeDetail", () => {
  it("shows the node's address, facts and standing", async () => {
    await renderNode(LEADER_ID);
    expect(screen.getByRole("heading", { level: 1 }).textContent).toBe("nuc-office");
    expect(screen.getByRole("link", { name: "https://nuc-office.local:7443" }).getAttribute("href")).toBe(
      "https://nuc-office.local:7443",
    );
    expect(screen.getByText("Intel Core i7-8559U")).toBeTruthy();
    expect(screen.getByText("linux Debian 13, amd64, 8 cores, 16G memory")).toBeTruthy();
    expect(screen.getByText("leader")).toBeTruthy();
    expect(screen.getByText("online")).toBeTruthy();
    expect(screen.getByText(`Homestead ${LEADER_VERSION}`)).toBeTruthy();
    expect(screen.getByText("210G of 512G")).toBeTruthy();
  });

  it("sends only the setting the user changed", async () => {
    const update = vi.fn((_req: NodesServiceUpdateRequest) => ({ confirmed: true }));
    await renderNode(LEADER_ID, { nodes: { update } });
    const save = screen.getByRole("button", { name: "Save" }) as HTMLButtonElement;
    expect(save.disabled).toBe(true);
    await fireEvent.input(screen.getByLabelText("Name"), { target: { value: "nuc-den" } });
    await fireEvent.click(save);
    expect(await screen.findByText("Saved.")).toBeTruthy();
    expect(update.mock.calls[0]?.[0]).toMatchObject({ id: LEADER_ID, name: "nuc-den" });
    expect(update.mock.calls[0]?.[0].priority).toBeUndefined();
  });

  it("says when a demotion of the leader waits for another node to confirm it", async () => {
    await renderNode(LEADER_ID, { nodes: { update: () => ({ confirmed: false }) } });
    await fireEvent.change(screen.getByLabelText("Priority"), { target: { value: String(Priority.NEVER) } });
    await fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(
      await screen.findByText(
        "The change is recorded and waiting for another node to confirm it. It finishes on its own; you do not need to try again.",
      ),
    ).toBeTruthy();
  });

  it("explains a refused change from the call's code table", async () => {
    const update = () => {
      throw new ConnectError("the last leader-eligible node", Code.FailedPrecondition);
    };
    await renderNode(LEADER_ID, { nodes: { update } });
    await fireEvent.change(screen.getByLabelText("Priority"), { target: { value: String(Priority.NEVER) } });
    await fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect((await screen.findByRole("alert")).textContent).toBe(
      "That would leave the cluster with no leader-eligible node. (the last leader-eligible node)",
    );
  });

  it("returns to the node list once a removal is confirmed", async () => {
    await renderNode(WORKER_ID, { nodes: { remove: () => ({ confirmed: true }) } });
    await fireEvent.click(screen.getByRole("button", { name: "Remove…" }));
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(location.hash).toBe("#/nodes"));
  });

  it("keeps the Remove dialog until its call answers, though Watch shows the node gone first", async () => {
    const leftFirst = held<void>();
    const answer = held<{ confirmed: boolean }>();
    await renderNode(WORKER_ID, {
      nodes: {
        async *watch(_req, ctx) {
          yield create(NodesServiceWatchResponseSchema, { event: { case: "snapshot", value: fixtureSnapshot() } });
          await leftFirst.promise;
          yield create(NodesServiceWatchResponseSchema, { event: { case: "nodeLeftId", value: WORKER_ID } });
          await new Promise((resolve) => ctx.signal.addEventListener("abort", resolve, { once: true }));
        },
        remove: () => answer.promise,
      },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Remove…" }));
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));

    leftFirst.resolve();
    expect(await screen.findByRole("heading", { name: "No such node" })).toBeTruthy();
    expect(screen.getByRole("dialog", { name: "Remove pi-attic?" })).toBeTruthy();

    answer.resolve({ confirmed: true });
    await vi.waitFor(() => expect(location.hash).toBe("#/nodes"));
  });

  it("shows a pending node's join code, and reviews it", async () => {
    await renderNode(PENDING_ID);
    expect(screen.getByText("waiting for approval")).toBeTruthy();
    await fireEvent.click(screen.getByRole("button", { name: "Review" }));
    expect(screen.getByRole("dialog", { name: "Approve mac-studio?" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Remove…" })).toBeNull();
  });

  it("draws memory against the total, and says so when the node reports no total", async () => {
    await renderNode(LEADER_ID);
    expect(screen.getByRole("img", { name: "Memory in use over the last hour" })).toBeTruthy();
    cleanup();

    const snapshot = fixtureSnapshot();
    for (const node of snapshot.nodes) {
      if (node.id === LEADER_ID && node.facts) node.facts.memTotalBytes = 0n;
    }
    await renderNode(LEADER_ID, { nodes: { watch: (_req, ctx) => snapshotThenHold(snapshot, ctx.signal) } });
    expect(screen.queryByRole("img", { name: "Memory in use over the last hour" })).toBeNull();
    expect(screen.getByText("It reports no total memory, so its memory use cannot be drawn.")).toBeTruthy();
  });

  it("says when no node has the id", async () => {
    await renderNode("00000000-0000-4000-8000-000000000000");
    expect(screen.getByRole("heading", { name: "No such node" })).toBeTruthy();
  });
});
