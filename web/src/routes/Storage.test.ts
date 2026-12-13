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
import {
  ELIGIBLE_ID,
  LEADER_ID,
  REMOVED_ID,
  fixtureTransport,
  viewThenHold,
  type FixtureOverrides,
} from "../testing/fixtures";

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

// The words on the page, in lower case, that no word of Storage's may be.
const NOT_SAID = ["smb", "mount", "volume", "machine", "password"];

afterEach(() => {
  location.hash = "";
});

describe("Storage", () => {
  it("says when there are no shares", async () => {
    renderStorage(create(WorkloadsViewSchema, {}));
    expect(await screen.findByText("No shares yet.")).toBeTruthy();
  });

  it("says what shares are for, in its own words, on the tab and in its dialog", async () => {
    renderStorage(create(WorkloadsViewSchema, { shares: [MEDIA] }));
    expect(await screen.findByText("Folders on one node, for containers on any node")).toBeTruthy();
    await fireEvent.click(screen.getByRole("button", { name: "Add a share" }));
    expect(within(dialog()).getByRole("heading", { name: "Add a share" })).toBeTruthy();
    const words = document.body.textContent?.toLowerCase() ?? "";
    for (const word of NOT_SAID) expect(words).not.toContain(word);
  });

  it("gives the column of buttons a header, which only a screen reader reads", async () => {
    renderStorage(create(WorkloadsViewSchema, { shares: [MEDIA] }));
    const headers = await screen.findAllByRole("columnheader");
    expect(headers.map((h) => h.textContent)).toEqual(["Name", "Node", "Folder", "Used by", "Actions"]);
    expect(headers[4]?.querySelector(".visually-hidden")?.textContent).toBe("Actions");
  });

  it("lists each share with its node and folder", async () => {
    const lost = create(ShareSchema, {
      id: "4c6e8a0b-2d4f-4a6c-9e8b-0a2c4e6f8b1d",
      name: "Scans",
      nodeId: REMOVED_ID,
      path: "/srv/scans",
    });
    renderStorage(create(WorkloadsViewSchema, { shares: [MEDIA, PHOTOS, lost] }));
    const rows = (await screen.findAllByRole("row")).slice(1);
    expect(rows.map((r) => [...r.querySelectorAll("td")].slice(0, 3).map((c) => c.textContent))).toEqual([
      ["Media", "nuc-office", "/srv/media"],
      ["Photos", "pi-garage", "/srv/photos"],
      ["Scans", "Unknown node", "/srv/scans"],
    ]);
  });

  it("adds a share on a member node, which the node checks as the cluster saves it", async () => {
    const save = vi.fn((_req: SharesServiceSaveRequest) => ({ id: MEDIA.id }));
    renderStorage(create(WorkloadsViewSchema, {}), { save });
    await fireEvent.click(await screen.findByRole("button", { name: "Add a share" }));
    // The members, by name: not the pending node.
    expect([...nodeBox().options].map((o) => o.text)).toEqual(["nuc-office", "pi-attic", "pi-garage"]);
    expect(nodeBox().selectedOptions[0]?.text).toBe("nuc-office");
    await fireEvent.input(box("Name"), { target: { value: "Photos" } });
    await fireEvent.change(nodeBox(), { target: { value: ELIGIBLE_ID } });
    await fireEvent.input(box("Folder on that node"), {
      target: { value: "/srv/photos" },
    });
    await fireEvent.click(within(dialog()).getByRole("button", { name: "Save" }));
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
    await fireEvent.click(within(dialog()).getByRole("button", { name: "Save" }));
    expect(await within(dialog()).findByText("no such folder on nuc-office")).toBeTruthy();
  });

  it("edits a share", async () => {
    const save = vi.fn((_req: SharesServiceSaveRequest) => ({ id: MEDIA.id }));
    renderStorage(create(WorkloadsViewSchema, { shares: [MEDIA] }), { save });
    await fireEvent.click(await screen.findByRole("button", { name: "Edit Media" }));
    expect(nodeBox().selectedOptions[0]?.text).toBe("nuc-office");
    expect(box("Folder on that node").value).toBe("/srv/media");
    await fireEvent.input(box("Folder on that node"), {
      target: { value: "/srv/films" },
    });
    await fireEvent.click(within(dialog()).getByRole("button", { name: "Save" }));
    await vi.waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0]?.[0]).toMatchObject({
      id: MEDIA.id,
      name: "Media",
      nodeId: LEADER_ID,
      path: "/srv/films",
    });
  });

  it("shows the node of a share it edits greyed, once the node is no longer a member", async () => {
    const lost = create(ShareSchema, {
      id: MEDIA.id,
      name: "Media",
      nodeId: REMOVED_ID,
      path: "/srv/media",
    });
    renderStorage(create(WorkloadsViewSchema, { shares: [lost] }));
    await fireEvent.click(await screen.findByRole("button", { name: "Edit Media" }));
    const chosen = nodeBox().selectedOptions[0];
    expect(chosen?.text).toBe("Unknown node");
    expect(chosen?.disabled).toBe(true);
  });

  it("shows the containers that use a share, which can't be removed then, and each node's problem", async () => {
    const used = create(ShareSchema, {
      id: MEDIA.id,
      name: "Media",
      nodeId: LEADER_ID,
      nodeName: "nuc-office",
      path: "/srv/media",
      usedBy: ["jellyfin", "sonarr"],
      problems: [
        {
          nodeId: ELIGIBLE_ID,
          nodeName: "pi-garage",
          problem: "nuc-office is offline",
        },
      ],
    });
    renderStorage(create(WorkloadsViewSchema, { shares: [used] }));
    const rows = (await screen.findAllByRole("row")).slice(1);
    expect(rows[0]?.querySelectorAll("td")[3]?.textContent).toBe("jellyfin, sonarr");
    expect(rows[1]?.textContent).toBe("pi-garage: nuc-office is offline");
    const remove = screen.getByRole("button", {
      name: "Remove Media",
    }) as HTMLButtonElement;
    expect(remove.disabled).toBe(true);
    // Why it can't be removed is on the page, and is the button's description.
    expect(
      screen.getByRole("button", {
        name: "Remove Media",
        description: "Used by jellyfin, sonarr",
      }),
    ).toBe(remove);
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
