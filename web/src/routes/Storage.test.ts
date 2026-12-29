import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "../App.svelte";
import {
  NodesServiceWatchResponseSchema,
  NetworkFolderSchema,
  WorkloadsViewSchema,
  type NetworkFoldersServiceRemoveRequest,
  type NetworkFoldersServiceSaveRequest,
  type WorkloadsView,
} from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import {
  ELIGIBLE_ID,
  LEADER_ID,
  REMOVED_ID,
  WORKER_ID,
  fixtureSnapshot,
  fixtureTransport,
  viewThenHold,
  type FixtureOverrides,
} from "../testing/fixtures";

const MEDIA = create(NetworkFolderSchema, {
  id: "2b8f4d6a-9c1e-4a3b-8d5f-7e9a1c3b5d70",
  name: "Media",
  nodeId: LEADER_ID,
  nodeName: "nuc-office",
  path: "/srv/media",
});
const PHOTOS = create(NetworkFolderSchema, {
  id: "9e1c3a5b-7d2f-4b6e-a8c0-2d4f6a8b0c19",
  name: "Photos",
  nodeId: ELIGIBLE_ID,
  nodeName: "pi-garage",
  path: "/srv/photos",
});
// Music is read only.
const MUSIC = create(NetworkFolderSchema, {
  id: "5d7f9b1c-3e5a-4c7e-8f0a-1b3d5f7a9c2e",
  name: "Music",
  nodeId: ELIGIBLE_ID,
  nodeName: "pi-garage",
  path: "/srv/music",
  readOnly: true,
});
// Scans is on a node removed.
const SCANS = create(NetworkFolderSchema, {
  id: "4c6e8a0b-2d4f-4a6c-9e8b-0a2c4e6f8b1d",
  name: "Scans",
  nodeId: REMOVED_ID,
  nodeRemoved: true,
  path: "/srv/scans",
});
// Films is a writable network folder on a folder Homestead can't write in yet, as
// its node reports.
const FILMS = create(NetworkFolderSchema, {
  id: "8a0c2e4f-6b8d-4a0c-b2e4-f6a8c0e2b4d6",
  name: "Films",
  nodeId: ELIGIBLE_ID,
  nodeName: "pi-garage",
  path: "/srv/films",
  problems: [{ nodeId: ELIGIBLE_ID, nodeName: "pi-garage", problem: "needs sudo homestead fix on pi-garage" }],
});
// Used is Media, used by two containers, one of whose nodes can't reach it.
const USED = create(NetworkFolderSchema, {
  id: MEDIA.id,
  name: "Media",
  nodeId: LEADER_ID,
  nodeName: "nuc-office",
  path: "/srv/media",
  usedBy: ["mediaserver", "sonarr"],
  problems: [{ nodeId: ELIGIBLE_ID, nodeName: "pi-garage", problem: "nuc-office is offline" }],
});

function renderStorage(view: WorkloadsView, networkFolders: FixtureOverrides["networkFolders"] = {}) {
  location.hash = "#/storage";
  const transport = fixtureTransport(undefined, {
    workloads: { watch: (_req, ctx) => viewThenHold(view, ctx.signal) },
    networkFolders,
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

function browseButton(): HTMLButtonElement {
  return within(dialog()).getByRole("button", { name: "Browse" }) as HTMLButtonElement;
}

// The folder picker, open over the network folder's dialog.
function picker(): HTMLElement {
  return screen.getByRole("dialog", { name: /^Folders on / });
}

// The folder the picker shows.
function shownFolder(): string | null | undefined {
  return picker().querySelector(".path")?.textContent;
}

// The picker's rows: each one's name, why it can't be a network folder or
// that Homestead can't write in it, and whether it can be gone into.
function pickerRows(): [string, string, boolean][] {
  const buttons = within(picker()).getByRole("list", { name: "Folders" }).querySelectorAll("button");
  return [...buttons].map((b) => [
    (b.querySelector("bdi") ?? b).textContent ?? "",
    b.querySelector(".hint")?.textContent ?? "",
    !b.disabled,
  ]);
}

function pickerButton(name: string | RegExp): HTMLButtonElement {
  return within(picker()).getByRole("button", { name }) as HTMLButtonElement;
}

// The network folder's dialog, under the picker when one is open.
function networkFolderDialog(): HTMLElement {
  return screen.getByRole("dialog", { name: /^(Add a network folder|Edit )/ });
}

function nodeBoxIn(d: HTMLElement): HTMLSelectElement {
  return within(d).getByLabelText("Node", { exact: true }) as HTMLSelectElement;
}

// Opens the picker for a new network folder on pi-garage, with the folder so far.
async function browseOnPiGarage(folder = ""): Promise<void> {
  await fireEvent.click(await screen.findByRole("button", { name: "Add a network folder" }));
  await fireEvent.change(nodeBox(), { target: { value: ELIGIBLE_ID } });
  await fireEvent.input(box("Folder on that node"), { target: { value: folder } });
  await fireEvent.click(browseButton());
  await vi.waitFor(() => expect(shownFolder()).toBeTruthy());
}

afterEach(() => {
  location.hash = "";
});

describe("Storage", () => {
  it("says when there are no network folders", async () => {
    renderStorage(create(WorkloadsViewSchema, {}));
    expect(await screen.findByText("No network folders yet.")).toBeTruthy();
  });

  it("says what network folders are for, in its own words, on the tab and in each dialog", async () => {
    const unknown = create(NetworkFolderSchema, { id: "6f8a0c2e-4b6d-4f8a-a0c2-e4b6d8f0a2c4", name: "Old", nodeId: "x", path: "/srv/old" });
    renderStorage(create(WorkloadsViewSchema, { networkFolders: [USED, PHOTOS, SCANS, unknown] }));
    expect(await screen.findByText("Folders on one node, for containers on any node")).toBeTruthy();
    expect(screen.getByText("Unknown node")).toBeTruthy();
    saysNoneOf();
    await fireEvent.click(screen.getByRole("button", { name: "Add a network folder" }));
    expect(within(dialog()).getByRole("heading", { name: "Add a network folder" })).toBeTruthy();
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
    renderStorage(create(WorkloadsViewSchema, { networkFolders: [MEDIA] }));
    const headers = await screen.findAllByRole("columnheader");
    expect(headers.map((h) => h.textContent)).toEqual(["Name", "Node", "Folder", "Used by", "Actions"]);
    expect(headers[4]?.querySelector(".visually-hidden")?.textContent).toBe("Actions");
  });

  it("lists each network folder with its node and folder", async () => {
    renderStorage(create(WorkloadsViewSchema, { networkFolders: [MEDIA, PHOTOS, SCANS] }));
    const rows = (await screen.findAllByRole("row")).slice(1);
    expect(rows.map((r) => [...r.querySelectorAll("td")].slice(0, 3).map((c) => c.textContent))).toEqual([
      ["Media", "nuc-office", "/srv/media"],
      ["Photos", "pi-garage", "/srv/photos"],
      ["Scans", "Removed node", "/srv/scans"],
    ]);
  });

  it("marks a read-only network folder", async () => {
    renderStorage(create(WorkloadsViewSchema, { networkFolders: [MEDIA, MUSIC] }));
    const rows = (await screen.findAllByRole("row")).slice(1);
    const folders = rows.map((r) => r.querySelectorAll("td")[2] as HTMLElement);
    expect(within(folders[1] as HTMLElement).getByText("read only")).toBeTruthy();
    expect(folders[1]?.querySelector("bdi")?.textContent).toBe("/srv/music");
    expect(within(folders[0] as HTMLElement).queryByText("read only")).toBeNull();
  });

  it("adds a network folder on a member node, which the node checks as the cluster saves it", async () => {
    const save = vi.fn((_req: NetworkFoldersServiceSaveRequest) => ({ id: MEDIA.id }));
    renderStorage(create(WorkloadsViewSchema, {}), { save });
    await fireEvent.click(await screen.findByRole("button", { name: "Add a network folder" }));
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
      readOnly: false,
    });
  });

  it("saves a network folder read only when its box is ticked, and edits one, which starts ticked", async () => {
    const save = vi.fn((_req: NetworkFoldersServiceSaveRequest) => ({ id: MUSIC.id }));
    renderStorage(create(WorkloadsViewSchema, { networkFolders: [MUSIC] }), { save });
    await fireEvent.click(await screen.findByRole("button", { name: "Add a network folder" }));
    expect(box("Read only").checked).toBe(false);
    await fireEvent.input(box("Name"), { target: { value: "Films" } });
    await fireEvent.change(nodeBox(), { target: { value: ELIGIBLE_ID } });
    await fireEvent.input(box("Folder on that node"), { target: { value: "/srv/films" } });
    await fireEvent.click(box("Read only"));
    await fireEvent.click(saveButton());
    await vi.waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0]?.[0]).toMatchObject({ id: "", path: "/srv/films", readOnly: true });
    await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    await fireEvent.click(screen.getByRole("button", { name: "Edit Music" }));
    expect(box("Read only").checked).toBe(true);
    expect(box("Read only").disabled).toBe(false);
    await fireEvent.click(box("Read only"));
    await fireEvent.click(saveButton());
    await vi.waitFor(() => expect(save).toHaveBeenCalledTimes(2));
    expect(save.mock.calls[1]?.[0]).toMatchObject({ id: MUSIC.id, path: "/srv/music", readOnly: false });
  });

  it("keeps the dialog open on a folder its node refuses, saying why", async () => {
    renderStorage(create(WorkloadsViewSchema, {}), {
      save: () => {
        throw new ConnectError("no such folder on nuc-office", Code.FailedPrecondition);
      },
    });
    await fireEvent.click(await screen.findByRole("button", { name: "Add a network folder" }));
    await fireEvent.change(nodeBox(), { target: { value: LEADER_ID } });
    await fireEvent.click(saveButton());
    expect(await within(dialog()).findByText("no such folder on nuc-office")).toBeTruthy();
  });

  it("edits a network folder", async () => {
    const save = vi.fn((_req: NetworkFoldersServiceSaveRequest) => ({ id: MEDIA.id }));
    renderStorage(create(WorkloadsViewSchema, { networkFolders: [MEDIA] }), { save });
    await fireEvent.click(await screen.findByRole("button", { name: "Edit Media" }));
    expect(nodeBox().selectedOptions[0]?.text).toBe("nuc-office");
    expect(box("Folder on that node").value).toBe("/srv/media");
    await fireEvent.input(box("Folder on that node"), { target: { value: "/srv/films" } });
    await fireEvent.click(saveButton());
    await vi.waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0]?.[0]).toMatchObject({ id: MEDIA.id, name: "Media", nodeId: LEADER_ID, path: "/srv/films" });
  });

  it("shows the node of a network folder it edits greyed, once the node is removed, and saves once a member is chosen", async () => {
    const save = vi.fn((_req: NetworkFoldersServiceSaveRequest) => ({ id: SCANS.id }));
    renderStorage(create(WorkloadsViewSchema, { networkFolders: [SCANS] }), { save });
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

  it("shows the containers that use a network folder, which can't be removed then, and each node's problem", async () => {
    renderStorage(create(WorkloadsViewSchema, { networkFolders: [USED] }));
    const rows = (await screen.findAllByRole("row")).slice(1);
    expect(rows[0]?.querySelectorAll("td")[3]?.textContent).toBe("mediaserver, sonarr");
    expect(rows[1]?.textContent).toBe("pi-garage: nuc-office is offline");
    const remove = screen.getByRole("button", { name: "Remove Media" }) as HTMLButtonElement;
    expect(remove.disabled).toBe(true);
    // Why it can't be removed is on the page, and is the button's description.
    expect(screen.getByRole("button", { name: "Remove Media", description: "Used by mediaserver, sonarr" })).toBe(remove);
  });

  it("shows the problem a network folder's own node reports in its own words, as one that needs the fix there", async () => {
    renderStorage(create(WorkloadsViewSchema, { networkFolders: [FILMS] }));
    const rows = (await screen.findAllByRole("row")).slice(1);
    expect(rows[1]?.textContent).toBe("needs sudo homestead fix on pi-garage");
    saysNoneOf();
  });

  it("greys Browse until a node is chosen, and while that node is offline, saying so", async () => {
    renderStorage(create(WorkloadsViewSchema, {}));
    await fireEvent.click(await screen.findByRole("button", { name: "Add a network folder" }));
    expect(browseButton().disabled).toBe(true);
    await fireEvent.change(nodeBox(), { target: { value: WORKER_ID } });
    expect(browseButton().disabled).toBe(true);
    expect(dialog().textContent).toContain("pi-attic is offline");
    await fireEvent.change(nodeBox(), { target: { value: ELIGIBLE_ID } });
    expect(browseButton().disabled).toBe(false);
    expect(dialog().textContent).not.toContain("is offline");
  });

  it("picks a folder on the node, going into folders and up, and Choose fills in the folder", async () => {
    renderStorage(create(WorkloadsViewSchema, {}));
    await browseOnPiGarage();
    expect(picker().querySelector("h2")?.textContent).toBe("Folders on pi-garage");
    expect(shownFolder()).toBe("/");
    expect(pickerRows()).toEqual([
      ["root", "Homestead can't read there", false],
      ["srv", "", true],
      ["var", "Homestead's own folder", true],
    ]);
    expect(within(picker()).getByText("3 folders")).toBeTruthy();
    await fireEvent.click(pickerButton(/^srv/));
    await vi.waitFor(() => expect(shownFolder()).toBe("/srv"));
    expect(pickerRows()).toEqual([
      ["Up", "", true],
      ["media", "", true],
      ["music", "Homestead can't write there", true],
      ["photos", "", true],
    ]);
    await fireEvent.click(pickerButton(/^media/));
    await vi.waitFor(() => expect(shownFolder()).toBe("/srv/media"));
    expect(within(picker()).getByText("No folders")).toBeTruthy();
    await fireEvent.click(pickerButton("Up"));
    await vi.waitFor(() => expect(shownFolder()).toBe("/srv"));
    await fireEvent.click(pickerButton(/^photos/));
    await vi.waitFor(() => expect(shownFolder()).toBe("/srv/photos"));
    saysNoneOf();
    await fireEvent.click(pickerButton("Choose"));
    await vi.waitFor(() => expect(screen.queryByRole("dialog", { name: /^Folders on / })).toBeNull());
    expect(box("Folder on that node").value).toBe("/srv/photos");
  });

  it("chooses a folder Homestead can't write in, leaving Read only free, and says under the folder what the network folder needs", async () => {
    const save = vi.fn((_req: NetworkFoldersServiceSaveRequest) => ({ id: FILMS.id }));
    renderStorage(create(WorkloadsViewSchema, {}), { save });
    await browseOnPiGarage("/srv/music");
    expect(shownFolder()).toBe("/srv/music");
    expect(within(picker()).getByText("Homestead can't write there")).toBeTruthy();
    expect(pickerButton("Choose").disabled).toBe(false);
    saysNoneOf();
    await fireEvent.click(pickerButton("Choose"));
    await vi.waitFor(() => expect(screen.queryByRole("dialog", { name: /^Folders on / })).toBeNull());
    expect(box("Folder on that node").value).toBe("/srv/music");
    expect(box("Read only").checked).toBe(false);
    expect(box("Read only").disabled).toBe(false);
    const needs = "needs sudo homestead fix on pi-garage";
    expect(within(dialog()).getByText(needs)).toBeTruthy();
    saysNoneOf();
    await fireEvent.click(box("Read only"));
    expect(dialog().textContent).not.toContain(needs);
    await fireEvent.click(box("Read only"));
    expect(dialog().textContent).toContain(needs);
    await fireEvent.input(box("Name"), { target: { value: "Music" } });
    await fireEvent.click(saveButton());
    await vi.waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0]?.[0]).toMatchObject({ nodeId: ELIGIBLE_ID, path: "/srv/music", readOnly: false });
  });

  it("says nothing of the fix once a folder Homestead can write is chosen, or the folder is changed by hand", async () => {
    const needs = "needs sudo homestead fix on pi-garage";
    renderStorage(create(WorkloadsViewSchema, {}));
    await browseOnPiGarage("/srv/music");
    await fireEvent.click(pickerButton("Choose"));
    await vi.waitFor(() => expect(dialog().textContent).toContain(needs));
    await fireEvent.click(browseButton());
    await vi.waitFor(() => expect(shownFolder()).toBe("/srv/music"));
    await fireEvent.click(pickerButton("Up"));
    await vi.waitFor(() => expect(shownFolder()).toBe("/srv"));
    await fireEvent.click(pickerButton(/^photos/));
    await vi.waitFor(() => expect(shownFolder()).toBe("/srv/photos"));
    expect(within(picker()).queryByText("Homestead can't write there")).toBeNull();
    await fireEvent.click(pickerButton("Choose"));
    await vi.waitFor(() => expect(screen.queryByRole("dialog", { name: /^Folders on / })).toBeNull());
    expect(box("Folder on that node").value).toBe("/srv/photos");
    expect(dialog().textContent).not.toContain(needs);

    await fireEvent.click(browseButton());
    await vi.waitFor(() => expect(shownFolder()).toBe("/srv/photos"));
    await fireEvent.click(pickerButton("Up"));
    await vi.waitFor(() => expect(shownFolder()).toBe("/srv"));
    await fireEvent.click(pickerButton(/^music/));
    await vi.waitFor(() => expect(shownFolder()).toBe("/srv/music"));
    await fireEvent.click(pickerButton("Choose"));
    await vi.waitFor(() => expect(dialog().textContent).toContain(needs));
    await fireEvent.input(box("Folder on that node"), { target: { value: "/srv/films" } });
    expect(dialog().textContent).not.toContain(needs);
  });

  it("greys a folder that can't be a network folder's, saying why, and Choose on one", async () => {
    renderStorage(create(WorkloadsViewSchema, {}));
    await browseOnPiGarage("/var/lib");
    expect(shownFolder()).toBe("/var/lib");
    expect(pickerRows()).toEqual([
      ["Up", "", true],
      ["homestead", "Homestead's own folder", false],
    ]);
    expect(pickerButton("Choose").disabled).toBe(true);
    expect(within(picker()).getByText("Can't choose: Homestead's own folder")).toBeTruthy();
    await fireEvent.click(pickerButton("Up"));
    await vi.waitFor(() => expect(shownFolder()).toBe("/var"));
    expect(pickerButton("Choose").disabled).toBe(true);
  });

  it("starts at the folder so far if the node lists it, and at / if not; Cancel leaves the folder as it was", async () => {
    renderStorage(create(WorkloadsViewSchema, { networkFolders: [PHOTOS] }));
    await fireEvent.click(await screen.findByRole("button", { name: "Edit Photos" }));
    await fireEvent.click(browseButton());
    await vi.waitFor(() => expect(shownFolder()).toBe("/srv/photos"));
    await fireEvent.click(pickerButton("Up"));
    await vi.waitFor(() => expect(shownFolder()).toBe("/srv"));
    await fireEvent.click(pickerButton("Cancel"));
    await vi.waitFor(() => expect(screen.queryByRole("dialog", { name: /^Folders on / })).toBeNull());
    expect(box("Folder on that node").value).toBe("/srv/photos");
    for (const folder of ["/srv/films", "srv/photos"]) {
      await fireEvent.input(box("Folder on that node"), { target: { value: folder } });
      await fireEvent.click(browseButton());
      await vi.waitFor(() => expect(shownFolder()).toBe("/"));
      await fireEvent.click(pickerButton("Cancel"));
      await vi.waitFor(() => expect(screen.queryByRole("dialog", { name: /^Folders on / })).toBeNull());
      expect(box("Folder on that node").value).toBe(folder);
    }
  });

  it("can be left while a listing runs: Cancel closes it and drops the listing, and Escape isn't refused", async () => {
    let listing: AbortSignal | undefined;
    renderStorage(create(WorkloadsViewSchema, {}), {
      // A listing that never ends until its caller gives up.
      browse: (_req, ctx) => {
        listing = ctx.signal;
        return new Promise((_resolve, reject) => {
          const end = (): void => reject(new ConnectError("the call was cancelled", Code.Canceled));
          if (ctx.signal.aborted) end();
          ctx.signal.addEventListener("abort", end, { once: true });
        });
      },
    });
    await fireEvent.click(await screen.findByRole("button", { name: "Add a network folder" }));
    await fireEvent.change(nodeBox(), { target: { value: ELIGIBLE_ID } });
    await fireEvent.click(browseButton());
    expect(within(picker()).getByText("Loading…")).toBeTruthy();
    const escape = new Event("cancel", { cancelable: true });
    picker().dispatchEvent(escape);
    expect(escape.defaultPrevented).toBe(false);
    expect(pickerButton("Cancel").disabled).toBe(false);
    await fireEvent.click(pickerButton("Cancel"));
    await vi.waitFor(() => expect(screen.queryByRole("dialog", { name: /^Folders on / })).toBeNull());
    await vi.waitFor(() => expect(listing?.aborted).toBe(true));
    expect(box("Folder on that node").value).toBe("");
  });

  it("keeps the folder shown when the node can't list the next, saying why", async () => {
    let calls = 0;
    renderStorage(create(WorkloadsViewSchema, {}), {
      browse: () => {
        calls++;
        if (calls > 1) throw new ConnectError("pi-garage is offline", Code.FailedPrecondition);
        return { folders: [{ name: "srv", canOpen: true }] };
      },
    });
    await browseOnPiGarage();
    await fireEvent.click(pickerButton(/^srv/));
    expect(await within(picker()).findByText("pi-garage is offline")).toBeTruthy();
    expect(shownFolder()).toBe("/");
    expect(pickerRows()).toEqual([["srv", "", true]]);
  });

  it("keeps a picker open for the node it was opened for, once that node leaves, saying so by name, and never opens one by itself", async () => {
    let leave = (): void => {};
    let gone = false;
    const left = new Promise<void>((resolve) => (leave = resolve));
    location.hash = "#/storage";
    const transport = fixtureTransport(undefined, {
      workloads: { watch: (_req, ctx) => viewThenHold(create(WorkloadsViewSchema, {}), ctx.signal) },
      // As the API answers: once pi-garage is gone, its record keeps no
      // name.
      networkFolders: {
        browse: () => {
          if (gone) throw new ConnectError("that node left", Code.FailedPrecondition);
          return { folders: [{ name: "srv", canOpen: true }] };
        },
      },
      nodes: {
        async *watch(_req, ctx) {
          yield create(NodesServiceWatchResponseSchema, { event: { case: "snapshot", value: fixtureSnapshot() } });
          await left;
          // pi-garage is the node missing the data key: it stops being one
          // as it leaves.
          yield create(NodesServiceWatchResponseSchema, { event: { case: "missingDataKey", value: { nodeIds: [] } } });
          yield create(NodesServiceWatchResponseSchema, { event: { case: "nodeLeftId", value: ELIGIBLE_ID } });
          await new Promise((resolve) => ctx.signal.addEventListener("abort", resolve, { once: true }));
        },
      },
    });
    render(App, { props: { clients: createClients(transport) } });
    await browseOnPiGarage();
    gone = true;
    leave();
    await vi.waitFor(() => expect([...nodeBoxIn(networkFolderDialog()).options].map((o) => o.text)).not.toContain("pi-garage"));
    expect(shownFolder()).toBe("/");
    await fireEvent.click(pickerButton(/^srv/));
    expect(await within(picker()).findByText("that node left")).toBeTruthy();
    expect(document.body.textContent).not.toContain(ELIGIBLE_ID);
    expect(shownFolder()).toBe("/");
    await fireEvent.click(pickerButton("Cancel"));
    await vi.waitFor(() => expect(screen.queryByRole("dialog", { name: /^Folders on / })).toBeNull());
    await fireEvent.change(nodeBox(), { target: { value: LEADER_ID } });
    expect(screen.queryByRole("dialog", { name: /^Folders on / })).toBeNull();
  });

  it("says why it can't go up, in the API's words, when Save's rule refuses the folder above", async () => {
    renderStorage(create(WorkloadsViewSchema, {}), {
      browse: (req) => {
        if (req.path.endsWith(" ")) throw new ConnectError("the folder starts or ends with a space", Code.InvalidArgument);
        return {};
      },
    });
    await browseOnPiGarage("/srv/foo /bar");
    expect(shownFolder()).toBe("/srv/foo /bar");
    await fireEvent.click(pickerButton("Up"));
    expect(await within(picker()).findByText("the folder starts or ends with a space")).toBeTruthy();
    expect(shownFolder()).toBe("/srv/foo /bar");
  });

  it("says when a folder holds more folders than the picker shows", async () => {
    renderStorage(create(WorkloadsViewSchema, {}), {
      browse: () => ({ folders: [{ name: "d0000", canOpen: true }], more: true }),
    });
    await browseOnPiGarage();
    expect(within(picker()).getByText("First 1000 folders")).toBeTruthy();
  });

  it("removes a network folder once asked", async () => {
    const remove = vi.fn((_req: NetworkFoldersServiceRemoveRequest) => ({}));
    renderStorage(create(WorkloadsViewSchema, { networkFolders: [MEDIA] }), { remove });
    await fireEvent.click(await screen.findByRole("button", { name: "Remove Media" }));
    expect(within(dialog()).getByText("Files in the folder stay")).toBeTruthy();
    await fireEvent.click(within(dialog()).getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(remove.mock.calls[0]?.[0].id).toBe(MEDIA.id);
  });
});
