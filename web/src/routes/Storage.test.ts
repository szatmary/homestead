import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "../App.svelte";
import {
  ShareSchema,
  WorkloadsViewSchema,
  type SharesServiceRemoveRequest,
  type SharesServiceSaveRequest,
  type WorkloadsView,
} from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import { ELIGIBLE_ID, LEADER_ID, REMOVED_ID, fixtureTransport, viewThenHold, type FixtureOverrides } from "../testing/fixtures";

const MEDIA = create(ShareSchema, {
  id: "2b8f4d6a-9c1e-4a3b-8d5f-7e9a1c3b5d70",
  name: "Media",
  nodeId: LEADER_ID,
  nodeName: "nuc-office",
  path: "/srv/media",
});
const PHOTOS = create(ShareSchema, {
  id: "9e1c3a5b-7d2f-4b6e-a8c0-2d4f6a8b0c19",
  name: "Photos",
  nodeId: ELIGIBLE_ID,
  nodeName: "pi-garage",
  path: "/srv/photos",
});
// Scans is on a node removed.
const SCANS = create(ShareSchema, {
  id: "4c6e8a0b-2d4f-4a6c-9e8b-0a2c4e6f8b1d",
  name: "Scans",
  nodeId: REMOVED_ID,
  nodeRemoved: true,
  path: "/srv/scans",
});
// Used is Media, used by two containers, one of whose nodes can't reach it.
const USED = create(ShareSchema, {
  id: MEDIA.id,
  name: "Media",
  nodeId: LEADER_ID,
  nodeName: "nuc-office",
  path: "/srv/media",
  usedBy: ["jellyfin", "sonarr"],
  problems: [{ nodeId: ELIGIBLE_ID, nodeName: "pi-garage", problem: "nuc-office is offline" }],
});

function renderStorage(view: WorkloadsView, shares: FixtureOverrides["shares"] = {}) {
  location.hash = "#/storage";
  const transport = fixtureTransport(undefined, {
    workloads: { watch: (_req, ctx) => viewThenHold(view, ctx.signal) },
    shares,
  });
  render(App, { props: { clients: createClients(transport) } });
}

function dialog(): HTMLElement {
  return screen.getByRole("dialog");
}

function box(label: string): HTMLInputElement {
  return within(dialog()).getByLabelText(label) as HTMLInputElement;
}

function nodeBox(): HTMLSelectElement {
  return within(dialog()).getByLabelText("Node") as HTMLSelectElement;
}

// The words, in lower case, that no word of Storage's may be.
const NOT_SAID = ["smb", "mount", "volume", "machine", "password"];

// saysNoneOf expects the page to say no word of NOT_SAID.
function saysNoneOf(): void {
  const words = document.body.textContent?.toLowerCase() ?? "";
  for (const word of NOT_SAID) expect(words).not.toContain(word);
}

function saveButton(): HTMLButtonElement {
  return within(dialog()).getByRole("button", { name: "Save" }) as HTMLButtonElement;
}

afterEach(() => {
  location.hash = "";
});

describe("Storage", () => {
  it("says when there are no shares", async () => {
    renderStorage(create(WorkloadsViewSchema, {}));
    expect(await screen.findByText("No shares yet.")).toBeTruthy();
  });

  it("says what shares are for, in its own words, on the tab and in each dialog", async () => {
    const unknown = create(ShareSchema, { id: "6f8a0c2e-4b6d-4f8a-a0c2-e4b6d8f0a2c4", name: "Old", nodeId: "x", path: "/srv/old" });
    renderStorage(create(WorkloadsViewSchema, { shares: [USED, PHOTOS, SCANS, unknown] }));
    expect(await screen.findByText("Folders on one node, for containers on any node")).toBeTruthy();
    expect(screen.getByText("Unknown node")).toBeTruthy();
    saysNoneOf();
    await fireEvent.click(screen.getByRole("button", { name: "Add a share" }));
    expect(within(dialog()).getByRole("heading", { name: "Add a share" })).toBeTruthy();
    saysNoneOf();
    await fireEvent.click(within(dialog()).getByRole("button", { name: "Cancel" }));
    await fireEvent.click(screen.getByRole("button", { name: "Edit Scans" }));
    expect(within(dialog()).getByRole("heading", { name: "Edit Scans" })).toBeTruthy();
    saysNoneOf();
    await fireEvent.click(within(dialog()).getByRole("button", { name: "Cancel" }));
    await fireEvent.click(screen.getByRole("button", { name: "Remove Photos" }));
    expect(within(dialog()).getByText("Files in the folder stay")).toBeTruthy();
    saysNoneOf();
  });

  it("gives the column of buttons a header, which only a screen reader reads", async () => {
    renderStorage(create(WorkloadsViewSchema, { shares: [MEDIA] }));
    const headers = await screen.findAllByRole("columnheader");
    expect(headers.map((h) => h.textContent)).toEqual(["Name", "Node", "Folder", "Used by", "Actions"]);
    expect(headers[4]?.querySelector(".visually-hidden")?.textContent).toBe("Actions");
  });

  it("lists each share with its node and folder", async () => {
    renderStorage(create(WorkloadsViewSchema, { shares: [MEDIA, PHOTOS, SCANS] }));
    const rows = (await screen.findAllByRole("row")).slice(1);
    expect(rows.map((r) => [...r.querySelectorAll("td")].slice(0, 3).map((c) => c.textContent))).toEqual([
      ["Media", "nuc-office", "/srv/media"],
      ["Photos", "pi-garage", "/srv/photos"],
      ["Scans", "Removed node", "/srv/scans"],
    ]);
  });

  it("adds a share on a member node, which the node checks as the cluster saves it", async () => {
    const save = vi.fn((_req: SharesServiceSaveRequest) => ({ id: MEDIA.id }));
    renderStorage(create(WorkloadsViewSchema, {}), { save });
    await fireEvent.click(await screen.findByRole("button", { name: "Add a share" }));
    // No node is chosen until the user chooses one of the members, by name:
    // not the pending node.
    expect([...nodeBox().options].map((o) => [o.text, o.disabled])).toEqual([
      ["Choose a node", true],
      ["nuc-office", false],
      ["pi-attic", false],
      ["pi-garage", false],
    ]);
    expect(nodeBox().selectedOptions[0]?.text).toBe("Choose a node");
    expect(saveButton().disabled).toBe(true);
    await fireEvent.input(box("Name"), { target: { value: "Photos" } });
    await fireEvent.change(nodeBox(), { target: { value: ELIGIBLE_ID } });
    await fireEvent.input(box("Folder on that node"), { target: { value: "/srv/photos" } });
    expect(saveButton().disabled).toBe(false);
    await fireEvent.click(saveButton());
    await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(save.mock.calls[0]?.[0]).toMatchObject({
      id: "",
      name: "Photos",
      nodeId: ELIGIBLE_ID,
      path: "/srv/photos",
    });
  });

  it("keeps the dialog open on a folder its node refuses, saying why", async () => {
    renderStorage(create(WorkloadsViewSchema, {}), {
      save: () => {
        throw new ConnectError("no such folder on nuc-office", Code.FailedPrecondition);
      },
    });
    await fireEvent.click(await screen.findByRole("button", { name: "Add a share" }));
    await fireEvent.change(nodeBox(), { target: { value: LEADER_ID } });
    await fireEvent.click(saveButton());
    expect(await within(dialog()).findByText("no such folder on nuc-office")).toBeTruthy();
  });

  it("edits a share", async () => {
    const save = vi.fn((_req: SharesServiceSaveRequest) => ({ id: MEDIA.id }));
    renderStorage(create(WorkloadsViewSchema, { shares: [MEDIA] }), { save });
    await fireEvent.click(await screen.findByRole("button", { name: "Edit Media" }));
    expect(nodeBox().selectedOptions[0]?.text).toBe("nuc-office");
    expect(box("Folder on that node").value).toBe("/srv/media");
    await fireEvent.input(box("Folder on that node"), { target: { value: "/srv/films" } });
    await fireEvent.click(saveButton());
    await vi.waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0]?.[0]).toMatchObject({ id: MEDIA.id, name: "Media", nodeId: LEADER_ID, path: "/srv/films" });
  });

  it("shows the node of a share it edits greyed, once the node is removed, and saves once a member is chosen", async () => {
    const save = vi.fn((_req: SharesServiceSaveRequest) => ({ id: SCANS.id }));
    renderStorage(create(WorkloadsViewSchema, { shares: [SCANS] }), { save });
    await fireEvent.click(await screen.findByRole("button", { name: "Edit Scans" }));
    const chosen = nodeBox().selectedOptions[0];
    expect(chosen?.text).toBe("Removed node");
    expect(chosen?.disabled).toBe(true);
    expect(saveButton().disabled).toBe(true);
    await fireEvent.change(nodeBox(), { target: { value: ELIGIBLE_ID } });
    await fireEvent.click(saveButton());
    await vi.waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0]?.[0]).toMatchObject({ id: SCANS.id, nodeId: ELIGIBLE_ID });
  });

  it("shows the containers that use a share, which can't be removed then, and each node's problem", async () => {
    renderStorage(create(WorkloadsViewSchema, { shares: [USED] }));
    const rows = (await screen.findAllByRole("row")).slice(1);
    expect(rows[0]?.querySelectorAll("td")[3]?.textContent).toBe("jellyfin, sonarr");
    expect(rows[1]?.textContent).toBe("pi-garage: nuc-office is offline");
    const remove = screen.getByRole("button", { name: "Remove Media" }) as HTMLButtonElement;
    expect(remove.disabled).toBe(true);
    // Why it can't be removed is on the page, and is the button's description.
    expect(screen.getByRole("button", { name: "Remove Media", description: "Used by jellyfin, sonarr" })).toBe(remove);
  });

  it("removes a share once asked", async () => {
    const remove = vi.fn((_req: SharesServiceRemoveRequest) => ({}));
    renderStorage(create(WorkloadsViewSchema, { shares: [MEDIA] }), { remove });
    await fireEvent.click(await screen.findByRole("button", { name: "Remove Media" }));
    expect(within(dialog()).getByText("Files in the folder stay")).toBeTruthy();
    await fireEvent.click(within(dialog()).getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(remove.mock.calls[0]?.[0].id).toBe(MEDIA.id);
  });
});
