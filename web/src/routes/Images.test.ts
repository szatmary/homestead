import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "../App.svelte";
import {
  ImagesServiceListResponseSchema,
  OtherImageSchema,
  ClusterCopySchema,
  ClusterCopyState,
  type ImagesServiceListResponse,
  type ImagesServiceRemoveRequest,
  type ClusterCopy,
} from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import { dateTime } from "../lib/format";
import { fixtureTransport, type FixtureOverrides } from "../testing/fixtures";

// Two nodes' copies of the registry's folder: node-a's in the state a,
// node-b's in the state b.
function copies(a: ClusterCopyState, b: ClusterCopyState): ClusterCopy[] {
  return [
    create(ClusterCopySchema, { nodeId: "id-a", nodeName: "node-a", folder: "/images", state: a }),
    create(ClusterCopySchema, { nodeId: "id-b", nodeName: "node-b", folder: "/images", state: b }),
  ];
}

const PUSHED = timestampFromDate(new Date(2026, 11, 3, 18, 5));

// Two tags of team/app, the latest first, whose images share a layer, so the registry holds
// less than their sizes add up to; both copies of the registry's folder are
// in sync.
const LISTED = create(ImagesServiceListResponseSchema, {
  images: [
    { repository: "team/app", tag: "2.0", digest: "sha256:2222", sizeBytes: 9_500_000n, pushedAt: PUSHED, usedBy: ["web"] },
    { repository: "team/app", tag: "1.0", digest: "sha256:1111", sizeBytes: 8_000_000n, pushedAt: PUSHED },
  ],
  totalBytes: 12_000_000n,
  pushAddress: "node-a.local:7443",
  clusterCopies: copies(ClusterCopyState.IN_SYNC, ClusterCopyState.IN_SYNC),
});

function renderImages(images: FixtureOverrides["images"], hash = "#/images") {
  location.hash = hash;
  render(App, { props: { clients: createClients(fixtureTransport(undefined, { images })) } });
}

// The text of each row of the table: its first two columns.
// (textContent keeps the template's own spaces around a name.)
function rows(): string[][] {
  return screen
    .getAllByRole("row")
    .slice(1)
    .map((r) => [...r.querySelectorAll("td")].slice(0, 2).map((c) => c.textContent?.replace(/\s+/g, " ").trim() ?? ""));
}

afterEach(() => {
  location.hash = "";
});

describe("Images", () => {
  it("lists the latest image of each repository alone, and the registry's size in all", async () => {
    renderImages({ list: () => LISTED });
    expect(await screen.findByRole("heading", { name: "Images" })).toBeTruthy();
    const link = await screen.findByRole("link", { name: "team/app:2.0" });
    expect(link.getAttribute("href")).toBe("#/images/team%2Fapp");
    expect(rows()).toEqual([["team/app:2.0 +1 older", "web"]]);
    expect(screen.getByText(dateTime(PUSHED))).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Remove/ })).toBeNull();
    expect(screen.getByText("12M in the registry")).toBeTruthy();
  });

  it.each([
    ["the copy in charge alone holds the pushes", ClusterCopyState.NOT_SYNCED, ClusterCopyState.DOWN],
    ["a copy is behind", ClusterCopyState.IN_SYNC, ClusterCopyState.BEHIND],
  ])("says the registry is not synced while %s", async (_, a, b) => {
    renderImages({ list: () => create(ImagesServiceListResponseSchema, { ...LISTED, clusterCopies: copies(a, b) }) });
    const total = await screen.findByText(/in the registry/);
    expect(total.textContent?.replace(/\s+/g, " ").trim()).toBe("12M in the registry, not synced");
    expect(within(total).getByText("not synced").classList.contains("warn")).toBe(true);
  });

  it("says nothing of the copies while all are in sync", async () => {
    renderImages({ list: () => LISTED });
    const total = await screen.findByText(/in the registry/);
    expect(total.textContent?.replace(/\s+/g, " ").trim()).toBe("12M in the registry");
  });

  it("folds the steps to push, closed", async () => {
    renderImages({ list: () => LISTED });
    const summary = (await screen.findByRole("heading", { name: "Push an image" })).closest("summary");
    expect(summary?.closest("details")?.open).toBe(false);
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
    expect(screen.queryByText(/in the registry$/)).toBeNull();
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

  it("lists the images containers use from elsewhere last, and who uses any tag of the registry's", async () => {
    const images = LISTED.images.map((i) => ({ ...i, usedBy: i.tag === "1.0" ? ["old"] : ["web"] }));
    const others = [create(OtherImageSchema, { name: "docker.io/library/nginx:1.29", usedBy: ["app1", "app2"] })];
    renderImages({ list: () => create(ImagesServiceListResponseSchema, { ...LISTED, images, others }) });
    await screen.findByRole("link", { name: "team/app:2.0" });
    expect(rows()).toEqual([
      ["team/app:2.0 +1 older", "web, old"],
      ["docker.io/library/nginx:1.29", "app1, app2"],
    ]);
    expect(screen.queryByRole("link", { name: /nginx/ })).toBeNull();
    expect(screen.getByRole("link", { name: "app2" }).getAttribute("href")).toBe("#/containers/app2");
  });

  it("names a container once that uses two tags of one image, beside an image from elsewhere of the repository's name", async () => {
    const images = LISTED.images.map((i) => ({ ...i, usedBy: ["web"] }));
    const others = [create(OtherImageSchema, { name: "team/app:2.0", usedBy: ["app1"] })];
    renderImages({ list: () => create(ImagesServiceListResponseSchema, { ...LISTED, images, others }) });
    await screen.findByRole("link", { name: "team/app:2.0" });
    expect(rows()).toEqual([
      ["team/app:2.0 +1 older", "web"],
      ["team/app:2.0", "app1"],
    ]);
  });

  it("lists a recipe with no image", async () => {
    renderImages({ list: () => create(ImagesServiceListResponseSchema, { recipes: ["team/new"] }) });
    const link = await screen.findByRole("link", { name: "team/new" });
    expect(link.getAttribute("href")).toBe("#/images/team%2Fnew");
    expect(rows()).toEqual([["team/new", ""]]);
    expect(screen.queryByRole("button", { name: /Remove/ })).toBeNull();
    expect(screen.queryByText(/in the registry$/)).toBeNull();
  });
});

describe("Image", () => {
  it("shows every tag, the latest first, and the containers that use each", async () => {
    renderImages({ list: () => LISTED }, "#/images/team%2Fapp");
    expect(await screen.findByRole("heading", { name: "team/app" })).toBeTruthy();
    await screen.findByText("1.0");
    expect(rows()).toEqual([
      ["2.0", "9.5M"],
      ["1.0", "8M"],
    ]);
    expect(screen.getByRole("link", { name: "web" }).getAttribute("href")).toBe("#/containers/web");
    expect(screen.queryByRole("heading", { name: "Recipe" })).toBeNull();
  });

  it("says when there are none", async () => {
    renderImages({ list: () => LISTED }, "#/images/team%2Fother");
    expect(await screen.findByText("No images")).toBeTruthy();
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
    renderImages({ list: () => listed, remove }, "#/images/team%2Fapp");
    await fireEvent.click(await screen.findByRole("button", { name: "Remove team/app:1.0" }));
    const dialog = screen.getByRole("dialog", { name: "Remove team/app:1.0?" });
    expect(within(dialog).getByText("Space freed an hour after the last push")).toBeTruthy();
    await fireEvent.click(within(dialog).getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(remove.mock.calls[0]?.[0]).toMatchObject({ repository: "team/app", tag: "1.0" });
    await vi.waitFor(() => expect(rows()).toEqual([["2.0", "9.5M"]]));
  });
});
