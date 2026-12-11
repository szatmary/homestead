import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "../App.svelte";
import { NodesServiceWatchResponseSchema, type NodesServiceUpdateRequest } from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import { nodeHref } from "../lib/route";
import { held } from "../testing/dialog";
import { keptView } from "../testing/workloads";
import {
  ELIGIBLE_ID,
  fixtureSnapshot,
  fixtureTransport,
  LEADER_ID,
  LEADER_VERSION,
  PENDING_ID,
  snapshotThenHold,
  viewThenHold,
  WORKER_ID,
  type FixtureOverrides,
} from "../testing/fixtures";

const SENTENCE = "At least one node must store the CA: turn it on for another node first.";
const WIRE = `daemon: node 8b4d2f6a is the only APPROVED node whose priority is not NEVER: the last leader-eligible node cannot be demoted or removed. ${SENTENCE}`;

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

  it("shows the Store CA checkbox, checked for a node that stores the CA, in place of never in the menu", async () => {
    await renderNode(LEADER_ID);
    expect((screen.getByRole("checkbox", { name: "Store CA" }) as HTMLInputElement).checked).toBe(true);
    const options = [...(screen.getByLabelText("Priority") as HTMLSelectElement).options].map((o) => o.textContent);
    expect(options).toEqual(["prefer", "normal", "avoid"]);
  });

  it("hides the priority menu for a node that does not store the CA", async () => {
    await renderNode(WORKER_ID);
    expect((screen.getByRole("checkbox", { name: "Store CA" }) as HTMLInputElement).checked).toBe(false);
    expect(screen.queryByLabelText("Priority")).toBeNull();
  });

  it("asks before it changes the box, and says when a demotion of the leader waits for another node", async () => {
    await renderNode(LEADER_ID, { nodes: { update: () => ({ confirmed: false }) } });
    await fireEvent.click(screen.getByRole("checkbox", { name: "Store CA" }));
    await fireEvent.click(screen.getByRole("button", { name: "Turn off" }));
    expect(
      await screen.findByText(
        "The change is recorded and waiting for another node to confirm it. It finishes on its own; you do not need to try again.",
      ),
    ).toBeTruthy();
  });

  it("shows the API's refusal to turn off the last node that stores the CA", async () => {
    const update = () => {
      throw new ConnectError(WIRE, Code.FailedPrecondition);
    };
    await renderNode(LEADER_ID, { nodes: { update } });
    await fireEvent.click(screen.getByRole("checkbox", { name: "Store CA" }));
    await fireEvent.click(screen.getByRole("button", { name: "Turn off" }));
    expect((await screen.findByRole("alert")).textContent).toBe(SENTENCE);
    expect(screen.getByRole("dialog").textContent?.split(SENTENCE)).toHaveLength(2);
  });

  it("disables the Store CA box while the form's own call runs", async () => {
    const answer = held<{ confirmed: boolean }>();
    await renderNode(LEADER_ID, { nodes: { update: () => answer.promise } });
    await fireEvent.input(screen.getByLabelText("Name"), { target: { value: "nuc-den" } });
    await fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect((screen.getByRole("checkbox", { name: "Store CA" }) as HTMLInputElement).disabled).toBe(true);
    answer.resolve({ confirmed: true });
    await screen.findByText("Saved.");
    expect((screen.getByRole("checkbox", { name: "Store CA" }) as HTMLInputElement).disabled).toBe(false);
  });

  it("asks, as a click on the box does, when the box's Store CA text is clicked", async () => {
    await renderNode(LEADER_ID);
    const box = screen.getByRole("checkbox", { name: "Store CA" }) as HTMLInputElement;
    await fireEvent.click(screen.getByText("Store CA"));
    expect(screen.getByRole("dialog", { name: "Stop storing the CA on nuc-office?" })).toBeTruthy();
    expect(box.checked).toBe(true);
  });

  it("does not ask again when the open dialog's text is clicked", async () => {
    await renderNode(LEADER_ID);
    const box = screen.getByRole("checkbox", { name: "Store CA" });
    await fireEvent.click(box);
    const clicks = vi.fn();
    box.addEventListener("click", clicks);
    await fireEvent.click(screen.getByText(/will delete its copy of the store/));
    expect(clicks).not.toHaveBeenCalled();
  });

  it("states the disk, and warns under Machine when the CA is on a disk that isn't encrypted", async () => {
    const warning =
      "This node stores the cluster's CA key and secrets on a disk that isn't encrypted. Anyone who takes the disk can read them.";
    await renderNode(LEADER_ID);
    expect(screen.getByText("Disk: encrypted")).toBeTruthy();
    expect(screen.queryByText(warning)).toBeNull();
    cleanup();
    await renderNode(ELIGIBLE_ID);
    expect(screen.getByText("Disk: not encrypted")).toBeTruthy();
    expect(screen.getByText(warning)).toBeTruthy();
  });

  it("does not warn for a worker, whose disk the CA is not on", async () => {
    await renderNode(WORKER_ID);
    expect(screen.getByText("Disk: can't tell")).toBeTruthy();
    expect(screen.queryByText(/stores the cluster's CA key/)).toBeNull();
  });

  it("says a node is in probation, though it already stores the CA", async () => {
    const snapshot = fixtureSnapshot();
    for (const node of snapshot.nodes) if (node.id === ELIGIBLE_ID) node.inProbation = true;
    await renderNode(ELIGIBLE_ID, { nodes: { watch: (_req, ctx) => snapshotThenHold(snapshot, ctx.signal) } });
    expect(screen.getByText("in probation")).toBeTruthy();
    expect(screen.getByText("stores the CA")).toBeTruthy();
  });

  describe("kept storage", () => {
    const KEPT = [
      { id: "rec-1", container: "web", nodeId: WORKER_ID },
      { id: "rec-2", container: "blog", nodeId: WORKER_ID, deleting: true },
      { id: "rec-3", container: "elsewhere", nodeId: ELIGIBLE_ID },
    ];

    function withKept(extra: FixtureOverrides["workloads"] = {}): FixtureOverrides {
      return { workloads: { watch: (_req, ctx) => viewThenHold(keptView(...KEPT), ctx.signal), ...extra } };
    }

    it("lists only this node's records: a container with Delete…, or deleting", async () => {
      await renderNode(WORKER_ID, withKept());
      expect(await screen.findByRole("heading", { name: "Kept storage" })).toBeTruthy();
      expect(screen.getByText("web")).toBeTruthy();
      expect(screen.getByRole("button", { name: "Delete… web" })).toBeTruthy();
      expect(screen.getByText("blog")).toBeTruthy();
      expect(screen.getByText("deleting")).toBeTruthy();
      expect(screen.queryByRole("button", { name: "Delete… blog" })).toBeNull();
      expect(screen.queryByText("elsewhere")).toBeNull();
    });

    it("has no section on a node with none", async () => {
      await renderNode(LEADER_ID, withKept());
      await screen.findByRole("heading", { name: "Usage" });
      expect(screen.queryByRole("heading", { name: "Kept storage" })).toBeNull();
    });

    it("asks, naming the container and the node, then calls DeleteStorage with the record's id", async () => {
      const deleteStorage = vi.fn((_req: { id: string }) => ({}));
      await renderNode(WORKER_ID, withKept({ deleteStorage }));
      await fireEvent.click(await screen.findByRole("button", { name: "Delete… web" }));
      const dialog = screen.getByRole("dialog");
      expect(dialog.querySelector("h2")?.textContent).toBe("Delete the stored data of web on pi-attic?");
      expect(deleteStorage).not.toHaveBeenCalled();
      await fireEvent.click(within(dialog).getByRole("button", { name: "Delete" }));
      await vi.waitFor(() => expect(deleteStorage).toHaveBeenCalledTimes(1));
      expect(deleteStorage.mock.calls[0]?.[0]).toMatchObject({ id: "rec-1" });
      await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    });

    it("shows a refused deletion in the dialog", async () => {
      await renderNode(
        WORKER_ID,
        withKept({
          deleteStorage: () => {
            throw new ConnectError("no such record", Code.NotFound);
          },
        }),
      );
      await fireEvent.click(await screen.findByRole("button", { name: "Delete… web" }));
      const dialog = screen.getByRole("dialog");
      await fireEvent.click(within(dialog).getByRole("button", { name: "Delete" }));
      expect((await within(dialog).findByRole("alert")).textContent).toMatch(/no such record/);
    });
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
