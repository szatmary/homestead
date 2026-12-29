import { create } from "@bufbuild/protobuf";
import { render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it } from "vitest";
import App from "../App.svelte";
import {
  NetworkFolderSchema,
  WorkloadsViewSchema,
  type WorkloadsView,
} from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import { workloadHref } from "../lib/route";
import {
  ELIGIBLE_ID,
  LEADER_ID,
  REMOVED_ID,
  fixtureTransport,
  viewThenHold,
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

function renderStorage(view: WorkloadsView) {
  location.hash = "#/storage";
  const transport = fixtureTransport(undefined, {
    workloads: { watch: (_req, ctx) => viewThenHold(view, ctx.signal) },
  });
  render(App, { props: { clients: createClients(transport) } });
}

// The words, in lower case, that no word of Storage's may be.
const NOT_SAID = ["smb", "mount", "volume", "machine", "password"];

// saysNoneOf expects the page to say no word of NOT_SAID.
function saysNoneOf(): void {
  const words = document.body.textContent?.toLowerCase() ?? "";
  for (const word of NOT_SAID) expect(words).not.toContain(word);
}

afterEach(() => {
  location.hash = "";
});

describe("Storage", () => {
  it("says when there are no network folders, with nothing to press", async () => {
    renderStorage(create(WorkloadsViewSchema, {}));
    expect(await screen.findByText("No network folders yet.")).toBeTruthy();
    expect(within(screen.getByRole("main")).queryByRole("button")).toBeNull();
  });

  it("says what network folders are for, in its own words", async () => {
    const unknown = create(NetworkFolderSchema, { id: "6f8a0c2e-4b6d-4f8a-a0c2-e4b6d8f0a2c4", name: "Old", nodeId: "x", path: "/srv/old" });
    renderStorage(create(WorkloadsViewSchema, { networkFolders: [USED, PHOTOS, SCANS, unknown] }));
    expect(await screen.findByText("Folders on one node, for containers on any node")).toBeTruthy();
    expect(screen.getByText("Unknown node")).toBeTruthy();
    saysNoneOf();
  });

  it("lists each network folder with its node and folder, with no button", async () => {
    renderStorage(create(WorkloadsViewSchema, { networkFolders: [MEDIA, PHOTOS, SCANS] }));
    const headers = await screen.findAllByRole("columnheader");
    expect(headers.map((h) => h.textContent)).toEqual(["Name", "Node", "Folder", "Used by"]);
    const rows = screen.getAllByRole("row").slice(1);
    expect(rows.map((r) => [...r.querySelectorAll("td")].slice(0, 3).map((c) => c.textContent))).toEqual([
      ["Media", "nuc-office", "/srv/media"],
      ["Photos", "pi-garage", "/srv/photos"],
      ["Scans", "Removed node", "/srv/scans"],
    ]);
    expect(within(screen.getByRole("main")).queryByRole("button")).toBeNull();
  });

  it("marks a read-only network folder", async () => {
    renderStorage(create(WorkloadsViewSchema, { networkFolders: [MEDIA, MUSIC] }));
    const rows = (await screen.findAllByRole("row")).slice(1);
    const folders = rows.map((r) => r.querySelectorAll("td")[2] as HTMLElement);
    expect(within(folders[1] as HTMLElement).getByText("read only")).toBeTruthy();
    expect(folders[1]?.querySelector("bdi")?.textContent).toBe("/srv/music");
    expect(within(folders[0] as HTMLElement).queryByText("read only")).toBeNull();
  });

  it("links each container that uses a network folder, and shows each node's problem", async () => {
    renderStorage(create(WorkloadsViewSchema, { networkFolders: [USED] }));
    const rows = (await screen.findAllByRole("row")).slice(1);
    const users = rows[0]?.querySelectorAll("td")[3] as HTMLElement;
    expect(users.textContent?.trim()).toBe("mediaserver, sonarr");
    expect(within(users).getAllByRole("link").map((a) => a.getAttribute("href"))).toEqual([
      workloadHref("mediaserver"),
      workloadHref("sonarr"),
    ]);
    expect(rows[1]?.textContent).toBe("pi-garage: nuc-office is offline");
  });

  it("shows the problem a network folder's own node reports in its own words, as one that needs the fix there", async () => {
    renderStorage(create(WorkloadsViewSchema, { networkFolders: [FILMS] }));
    const rows = (await screen.findAllByRole("row")).slice(1);
    expect(rows[1]?.textContent).toBe("needs sudo homestead fix on pi-garage");
    saysNoneOf();
  });
});
