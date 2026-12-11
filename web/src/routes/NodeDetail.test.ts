import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "../App.svelte";
import { NodesServiceWatchResponseSchema, type NodesServiceUpdateRequest } from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import {
  CA_ON_PLAIN_DISK_DETAIL,
  CA_ON_PLAIN_DISK_WARNING,
  dateTime,
  MISSING_DATA_KEY_WARNING,
  SKEWED_WARNING,
} from "../lib/format";
import { nodeHref } from "../lib/route";
import { held } from "../testing/dialog";
import { keptView } from "../testing/workloads";
import {
  ELIGIBLE_ID,
  fixtureDevices,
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

// The Machine list's Disk encryption value.
function encryption(): string | undefined {
  return screen.getByText("Disk encryption").nextElementSibling?.textContent?.trim();
}

// The page's panels, by their headings, in order.
function panels(): (string | null)[] {
  return screen.getAllByRole("region").map((r) => within(r).getByRole("heading", { level: 2 }).textContent);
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
    expect(screen.getByText("Homestead 1e615bf").getAttribute("title")).toBe(LEADER_VERSION);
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

  it("states the disk encryption under Machine, and warns right under the Store CA box when the CA is on a disk that isn't encrypted", async () => {
    await renderNode(LEADER_ID);
    expect(encryption()).toBe("encrypted");
    expect(screen.queryByText(CA_ON_PLAIN_DISK_WARNING)).toBeNull();
    cleanup();
    await renderNode(ELIGIBLE_ID);
    expect(encryption()).toBe("not encrypted");
    // The warning describes the box, and comes right after it.
    const box = screen.getByRole("checkbox", { name: "Store CA" });
    const warning = document.getElementById(box.getAttribute("aria-describedby") ?? "");
    expect(warning?.textContent?.trim()).toBe(`⚠ ${CA_ON_PLAIN_DISK_WARNING}`);
    expect(warning?.previousElementSibling?.contains(box)).toBe(true);
    expect(warning?.getAttribute("title")).toBe(CA_ON_PLAIN_DISK_DETAIL);
  });

  it("does not warn for a worker, whose disk the CA is not on, and says why it can't tell under the words", async () => {
    await renderNode(WORKER_ID);
    expect(encryption()).toBe("can't tell its Homestead doesn't report it");
    expect(screen.queryByText(CA_ON_PLAIN_DISK_WARNING)).toBeNull();
  });

  it("says what a missing data key and a skewed clock mean, under the title", async () => {
    await renderNode(ELIGIBLE_ID);
    expect(screen.getByText(MISSING_DATA_KEY_WARNING)).toBeTruthy();
    expect(screen.queryByText(SKEWED_WARNING)).toBeNull();
    cleanup();

    const snapshot = fixtureSnapshot();
    for (const node of snapshot.nodes) if (node.id === LEADER_ID) node.skewed = true;
    await renderNode(LEADER_ID, { nodes: { watch: (_req, ctx) => snapshotThenHold(snapshot, ctx.signal) } });
    expect(screen.getByText(SKEWED_WARNING)).toBeTruthy();
    expect(screen.queryByText(MISSING_DATA_KEY_WARNING)).toBeNull();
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

    it("is its own panel, between Settings and Remove", async () => {
      await renderNode(WORKER_ID, withKept());
      const panel = within(await screen.findByRole("region", { name: "Kept storage" }));
      expect(panel.getByRole("button", { name: "Delete… web" })).toBeTruthy();
      expect(panel.getByText("deleting")).toBeTruthy();
      expect(panels()).toEqual(["Usage", "Machine", "Settings", "Kept storage", "Remove"]);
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
    expect(screen.getByText("482913")).toBeTruthy();
    await fireEvent.click(screen.getByRole("button", { name: "Review" }));
    expect(screen.getByRole("dialog", { name: "Approve mac-studio?" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Remove…" })).toBeNull();
  });

  it("draws memory against the total, and says so when the node reports no total", async () => {
    await renderNode(LEADER_ID);
    expect(await screen.findByRole("img", { name: "Memory in use over the last hour, 6.1G to 6.1G" })).toBeTruthy();
    cleanup();

    const snapshot = fixtureSnapshot();
    for (const node of snapshot.nodes) {
      if (node.id === LEADER_ID && node.facts) node.facts.memTotalBytes = 0n;
    }
    await renderNode(LEADER_ID, { nodes: { watch: (_req, ctx) => snapshotThenHold(snapshot, ctx.signal) } });
    expect(screen.queryByRole("img", { name: /^Memory/ })).toBeNull();
    expect(screen.getByText("no total").closest("dd")?.textContent).toBe("6.1G no total");
  });

  it("puts each figure's last hour beside it, in the Usage panel, with its range for a screen reader", async () => {
    await renderNode(LEADER_ID);
    const usage = within(screen.getByRole("region", { name: "Usage" }));
    const lines = [
      ["CPU", /^CPU over the last hour, \d+% to \d+%$/],
      ["Memory", /^Memory in use over the last hour, /],
      ["GPU", /^GPU over the last hour, \d+% to \d+%$/],
    ] as const;
    for (const [figure, name] of lines) {
      const row = (await usage.findByRole("img", { name })).closest("div");
      expect(row?.querySelector("dt")?.textContent).toBe(figure);
    }
    expect(usage.getByText("Last hour")).toBeTruthy();
    expect(usage.getByText("GPU memory").nextElementSibling?.textContent).toBe("900M");
    expect(usage.queryByText(/^Last reported/)).toBeNull();
  });

  it("draws the hour of a GPU that shares the machine's memory, with no GPU memory of its own", async () => {
    const snapshot = fixtureSnapshot();
    for (const node of snapshot.nodes) {
      const reading = node.id === LEADER_ID ? node.usage?.gpu?.reading : undefined;
      if (reading?.case === "measured") reading.value.memUsedBytes = undefined;
    }
    await renderNode(LEADER_ID, { nodes: { watch: (_req, ctx) => snapshotThenHold(snapshot, ctx.signal) } });
    const usage = within(screen.getByRole("region", { name: "Usage" }));
    expect(await usage.findByRole("img", { name: /^GPU over the last hour, \d+% to \d+%$/ })).toBeTruthy();
    expect(usage.queryByText("GPU memory")).toBeNull();
  });

  it("says when an offline node last reported its usage, and that its lines end then", async () => {
    const at = new Date(2026, 11, 4, 9, 12);
    const snapshot = fixtureSnapshot();
    for (const node of snapshot.nodes) if (node.id === WORKER_ID && node.usage) node.usage.at = timestampFromDate(at);
    await renderNode(WORKER_ID, { nodes: { watch: (_req, ctx) => snapshotThenHold(snapshot, ctx.signal) } });
    const usage = within(screen.getByRole("region", { name: "Usage" }));
    expect(usage.getByText("Last reported 09:12").getAttribute("title")).toBe(
      `last reported ${dateTime(timestampFromDate(at))}`,
    );
    expect(usage.getByText("Hour to 09:12")).toBeTruthy();
    expect(await usage.findByRole("img", { name: /^CPU over the hour to 09:12, / })).toBeTruthy();
    expect(usage.queryByText("Last hour")).toBeNull();
  });

  it("says when an approved node has reported no usage yet", async () => {
    const snapshot = fixtureSnapshot();
    for (const node of snapshot.nodes) if (node.id === LEADER_ID) node.usage = undefined;
    await renderNode(LEADER_ID, { nodes: { watch: (_req, ctx) => snapshotThenHold(snapshot, ctx.signal) } });
    const usage = within(screen.getByRole("region", { name: "Usage" }));
    expect(usage.getByText("No usage reported yet").getAttribute("title")).toBe(
      "none reported since the node serving this page started",
    );
    expect(usage.queryByRole("img")).toBeNull();
  });

  it("shows Usage, Machine, Settings and Remove, in that order, for an approved node, and Machine alone for a pending one", async () => {
    await renderNode(LEADER_ID);
    expect(panels()).toEqual(["Usage", "Machine", "Settings", "Remove"]);
    cleanup();
    await renderNode(PENDING_ID);
    expect(panels()).toEqual(["Machine"]);
  });

  describe("devices", () => {
    // The fixture cluster with the leader listing devices.
    function withDevices(): FixtureOverrides {
      const snapshot = fixtureSnapshot();
      for (const node of snapshot.nodes) if (node.id === LEADER_ID) node.devices = fixtureDevices();
      return { nodes: { watch: (_req, ctx) => snapshotThenHold(snapshot, ctx.signal) } };
    }

    it("is its own panel, right after Usage", async () => {
      await renderNode(LEADER_ID, withDevices());
      const panel = within(await screen.findByRole("region", { name: "Devices" }));
      expect(panel.getByRole("button", { name: "Unshare… gpu" })).toBeTruthy();
      expect(panels()).toEqual(["Usage", "Devices", "Machine", "Settings", "Remove"]);
    });

    it("has no panel on a node that lists none", async () => {
      await renderNode(ELIGIBLE_ID, withDevices());
      await screen.findByRole("heading", { name: "Usage" });
      expect(screen.queryByRole("heading", { name: "Devices" })).toBeNull();
    });
  });

  it("says when no node has the id", async () => {
    await renderNode("00000000-0000-4000-8000-000000000000");
    expect(screen.getByRole("heading", { name: "No such node" })).toBeTruthy();
  });
});
