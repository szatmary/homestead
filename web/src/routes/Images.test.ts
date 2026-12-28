import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "../App.svelte";
import {
  ImagesServiceListResponseSchema,
  SyncedCopySchema,
  SyncedState,
  type ImagesServiceListResponse,
  type ImagesServiceRemoveRequest,
  type SyncedCopy,
} from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import { fixtureTransport, type FixtureOverrides } from "../testing/fixtures";

// Two nodes' copies of the registry's folder: node-a's in the state a,
// node-b's in the state b.
function copies(a: SyncedState, b: SyncedState): SyncedCopy[] {
  return [
    create(SyncedCopySchema, { nodeId: "id-a", nodeName: "node-a", folder: "/images", state: a }),
    create(SyncedCopySchema, { nodeId: "id-b", nodeName: "node-b", folder: "/images", state: b }),
  ];
}

// Two tags of team/app, whose images share a layer, so the registry holds
// less than their sizes add up to; both copies of the registry's folder are
// in sync.
const LISTED = create(ImagesServiceListResponseSchema, {
  images: [
    { repository: "team/app", tag: "1.0", digest: "sha256:1111", sizeBytes: 8_000_000n },
    { repository: "team/app", tag: "2.0", digest: "sha256:2222", sizeBytes: 9_500_000n },
  ],
  totalBytes: 12_000_000n,
  pushAddress: "node-a.local:7443",
  synced: copies(SyncedState.IN_SYNC, SyncedState.IN_SYNC),
});

function renderImages(images: FixtureOverrides["images"]) {
  location.hash = "#/images";
  render(App, { props: { clients: createClients(fixtureTransport(undefined, { images })) } });
}

// The text of each row of the table: the image, and its size.
// (textContent keeps the template's own spaces around a name.)
function rows(): string[][] {
  return screen
    .getAllByRole("row")
    .slice(1)
    .map((r) => [...r.querySelectorAll("td")].slice(0, 2).map((c) => c.textContent?.trim() ?? ""));
}

afterEach(() => {
  location.hash = "";
});

describe("Images", () => {
  it("lists each tag and its size, and the registry's size in all", async () => {
    renderImages({ list: () => LISTED });
    expect(await screen.findByRole("heading", { name: "Images" })).toBeTruthy();
    await screen.findByText("team/app:1.0");
    expect(rows()).toEqual([
      ["team/app:1.0", "8M"],
      ["team/app:2.0", "9.5M"],
    ]);
    expect(screen.getByText("12M in all")).toBeTruthy();
  });

  it.each([
    ["the copy in charge alone holds the pushes", SyncedState.NOT_SYNCED, SyncedState.DOWN],
    ["a copy is behind", SyncedState.IN_SYNC, SyncedState.BEHIND],
  ])("says the registry is not synced while %s", async (_, a, b) => {
    renderImages({ list: () => create(ImagesServiceListResponseSchema, { ...LISTED, synced: copies(a, b) }) });
    const total = await screen.findByText(/in all/);
    expect(total.textContent?.replace(/\s+/g, " ").trim()).toBe("12M in all, not synced");
    expect(within(total).getByText("not synced").classList.contains("warn")).toBe(true);
  });

  it("says nothing of the copies while all are in sync", async () => {
    renderImages({ list: () => LISTED });
    const total = await screen.findByText(/in all/);
    expect(total.textContent?.replace(/\s+/g, " ").trim()).toBe("12M in all");
  });

  it("shows the steps to push to this node, and to run what was pushed", async () => {
    renderImages({ list: () => LISTED });
    const steps = await screen.findByRole("list", { name: "Push an image" });
    // Each client and the folder it reads the CA from.
    const folders = Object.fromEntries(
      [...steps.querySelectorAll("li:first-child dt")].map((dt) => [dt.textContent, dt.nextElementSibling?.textContent]),
    );
    expect(folders).toEqual({
      "Podman on Linux": "~/.config/containers/certs.d/node-a.local:7443/ca.crt",
      "Podman on a Mac": "the same, inside podman machine ssh",
      "Docker on Linux": "/etc/docker/certs.d/node-a.local:7443/ca.crt",
      "Docker Desktop": "~/.docker/certs.d/node-a.local:7443/ca.crt",
    });
    expect(steps.textContent).toContain("Log in: any user name, the admin password");
    expect(within(steps).getByText("podman login node-a.local:7443")).toBeTruthy();
    expect(within(steps).getByText("docker login node-a.local:7443")).toBeTruthy();
    expect(within(steps).getByText("podman push <image> node-a.local:7443/<repo>:<tag>")).toBeTruthy();
    expect(within(steps).getByText("Image=registry.homestead.internal/<repo>:<tag>")).toBeTruthy();
    expect(within(steps).getByRole("link", { name: "web CA" }).getAttribute("href")).toBe("#/settings");
  });

  it("says when there are no images, and still how to push one", async () => {
    renderImages({ list: () => create(ImagesServiceListResponseSchema, { pushAddress: "node-a.local:7443" }) });
    expect(await screen.findByText("No images yet.")).toBeTruthy();
    expect(screen.queryByText(/in all$/)).toBeNull();
    expect(screen.getByText("podman push <image> node-a.local:7443/<repo>:<tag>")).toBeTruthy();
  });

  it("says why when the registry can't be reached, once", async () => {
    renderImages({
      list: () => {
        throw new ConnectError("it answered 503 Service Unavailable", Code.Unavailable);
      },
    });
    expect(await screen.findByText("Can't reach the images now. (it answered 503 Service Unavailable)")).toBeTruthy();
  });

  it("removes a tag once the dialog is confirmed, and lists the images again", async () => {
    let listed: ImagesServiceListResponse = LISTED;
    const remove = vi.fn((req: ImagesServiceRemoveRequest) => {
      listed = create(ImagesServiceListResponseSchema, {
        ...LISTED,
        images: LISTED.images.filter((i) => i.tag !== req.tag),
      });
      return {};
    });
    renderImages({ list: () => listed, remove });
    await fireEvent.click(await screen.findByRole("button", { name: "Remove team/app:1.0" }));
    const dialog = screen.getByRole("dialog", { name: "Remove team/app:1.0?" });
    expect(within(dialog).getByText("Space freed an hour after the last push")).toBeTruthy();
    await fireEvent.click(within(dialog).getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(remove.mock.calls[0]?.[0]).toMatchObject({ repository: "team/app", tag: "1.0" });
    await vi.waitFor(() => expect(rows()).toEqual([["team/app:2.0", "9.5M"]]));
  });

  it("links an image with a recipe", async () => {
    renderImages({ list: () => create(ImagesServiceListResponseSchema, { ...LISTED, recipes: ["team/app"] }) });
    const links = await screen.findAllByRole("link", { name: "team/app" });
    expect(links.map((l) => l.getAttribute("href"))).toEqual(["#/images/team%2Fapp", "#/images/team%2Fapp"]);
    expect(rows()).toEqual([
      ["team/app:1.0", "8M"],
      ["team/app:2.0", "9.5M"],
    ]);
  });

  it("lists a recipe with no image", async () => {
    renderImages({ list: () => create(ImagesServiceListResponseSchema, { recipes: ["team/new"] }) });
    const link = await screen.findByRole("link", { name: "team/new" });
    expect(link.getAttribute("href")).toBe("#/images/team%2Fnew");
    expect(rows()).toEqual([["team/new", ""]]);
    expect(screen.queryByRole("button", { name: /Remove/ })).toBeNull();
    expect(screen.queryByText(/in all$/)).toBeNull();
  });
});
