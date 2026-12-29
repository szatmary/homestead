import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import App from "../App.svelte";
import {
  ImageChange_State,
  ImageCheck_State,
  ImageCheckSchema,
  ImagesServiceCheckResponseSchema,
  ImagesServiceListResponseSchema,
  OtherImageSchema,
  ClusterCopySchema,
  ClusterCopyState,
  WorkloadSchema,
  WorkloadsServiceWatchResponseSchema,
  type ImagesServiceCheckResponse,
  type ImagesServiceListResponse,
  type ImagesServiceRemoveRequest,
  type ClusterCopy,
  type Workload,
  type WorkloadsServiceUpdateImageRequest,
  type WorkloadsServiceWatchResponse,
} from "../gen/homestead/v1/public_pb";
import { WorkloadState } from "../gen/homestead/v1/records_pb";
import { createClients } from "../lib/api";
import { dateTime } from "../lib/format";
import { held } from "../testing/dialog";
import { Feed } from "../testing/feed";
import { fixtureTransport, type FixtureOverrides } from "../testing/fixtures";
import { container, viewOf } from "../testing/workloads";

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

describe("Image updates", () => {
  const { CURRENT, UPDATE_AVAILABLE, FIXED, UNKNOWN } = ImageCheck_State;
  const NGINX = "docker.io/library/nginx:latest";
  type Check = Partial<{ state: ImageCheck_State; version: string; newVersion: string; error: string }>;

  // A running container of NGINX, checked as check says; not checked if it is
  // undefined.
  function app(name: string, check?: Check, more: MessageInitShape<typeof WorkloadSchema> = {}): Workload {
    const imageCheck = check === undefined ? undefined : create(ImageCheckSchema, { container: name, image: NGINX, ...check });
    return container(name, NGINX, [WorkloadState.RUNNING], { imageCheck, ...more });
  }

  // Shows the tab with one image, NGINX, that the containers use, and returns
  // the feed that takes later views.
  function renderApps(apps: Workload[], overrides: Pick<FixtureOverrides, "images" | "workloads"> = {}) {
    location.hash = "#/images";
    const feed = new Feed<WorkloadsServiceWatchResponse>();
    const show = (...now: Workload[]) => feed.push(create(WorkloadsServiceWatchResponseSchema, { view: viewOf(...now) }));
    show(...apps);
    const listed = create(ImagesServiceListResponseSchema, { others: [{ name: NGINX, usedBy: apps.map((w) => w.name) }] });
    const transport = fixtureTransport(undefined, {
      images: { list: () => listed, ...overrides.images },
      workloads: { watch: (_req, ctx) => feed.serve(ctx.signal), ...overrides.workloads },
    });
    render(App, { props: { clients: createClients(transport) } });
    return { show };
  }

  // The words of each group of containers that stand the same: their names,
  // how, and the buttons.
  async function groups(): Promise<string[]> {
    const list = await screen.findByRole("list", { name: `${NGINX} is used by` });
    return within(list)
      .getAllByRole("listitem")
      .map((g) => [...g.querySelectorAll("a, p, button")].map((el) => el.textContent?.trim()).join(" "));
  }

  it("checks as the tab opens, and lists the images before the answer", async () => {
    const answer = held<ImagesServiceCheckResponse>();
    const check = vi.fn(() => answer.promise);
    renderApps([app("app1")], { images: { check } });
    expect(await screen.findByRole("link", { name: "app1" })).toBeTruthy();
    const status = within(screen.getByRole("main")).getByRole("status");
    expect(status.textContent).toBe("Checking for updates…");
    expect(check).toHaveBeenCalledTimes(1);
    answer.resolve(create(ImagesServiceCheckResponseSchema));
    await vi.waitFor(() => expect(status.textContent).toBe(""));
    expect(status.isConnected).toBe(true);
  });

  it("says why the check failed, beside the images", async () => {
    renderApps([app("app1")], {
      images: {
        check: () => {
          throw new ConnectError("node-b didn't answer", Code.Unavailable);
        },
      },
    });
    expect((await screen.findByRole("alert")).textContent).toBe("Can't check for updates now. (node-b didn't answer)");
    expect(screen.getByRole("link", { name: "app1" })).toBeTruthy();
  });

  it.each<[string, Check | undefined, string]>([
    ["both versions", { state: UPDATE_AVAILABLE, version: "1.2", newVersion: "1.3" }, "app1 Update available 1.2 → 1.3 Update app1"],
    ["one version", { state: UPDATE_AVAILABLE, newVersion: "1.3" }, "app1 Update available Update app1"],
    ["one version twice", { state: UPDATE_AVAILABLE, version: "1.2", newVersion: "1.2" }, "app1 Update available Update app1"],
    [
      "a version that couldn't be read",
      { state: UPDATE_AVAILABLE, error: "a version: not found" },
      "app1 Update available a version: not found Update app1",
    ],
    ["the image it runs", { state: CURRENT }, "app1 Up to date"],
    ["what can't be told", { state: UNKNOWN, error: "node-b didn't answer" }, "app1 Unknown: node-b didn't answer"],
    ["a digest", { state: FIXED }, "app1"],
    ["no check", undefined, "app1"],
  ])("says how a container stands with %s", async (_, check, words) => {
    renderApps([app("app1", check)]);
    await vi.waitFor(async () => expect(await groups()).toEqual([words]));
  });

  it("has a button for each container with an update, those that stand the same together", async () => {
    renderApps([app("app1", { state: UPDATE_AVAILABLE }), app("app2", { state: CURRENT }), app("app3", { state: UPDATE_AVAILABLE })]);
    await vi.waitFor(async () =>
      expect(await groups()).toEqual(["app1 app3 Update available Update app1 Update app3", "app2 Up to date"]),
    );
  });

  it("asks first, naming what restarts, then updates, and follows the watch to the end", async () => {
    const updateImage = vi.fn((_req: WorkloadsServiceUpdateImageRequest) => ({}));
    const available = { state: UPDATE_AVAILABLE, version: "1.2", newVersion: "1.3" };
    const { show } = renderApps([app("app1", available)], { workloads: { updateImage } });
    await fireEvent.click(await screen.findByRole("button", { name: "Update app1" }));
    const dialog = screen.getByRole("dialog", { name: "Update app1?" });
    expect(within(dialog).getByText("1.2 → 1.3")).toBeTruthy();
    expect(dialog.textContent).toContain("Restarts app1 once downloaded");
    expect(updateImage).not.toHaveBeenCalled();
    await fireEvent.click(within(dialog).getByRole("button", { name: "Update" }));
    await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(updateImage.mock.calls[0]?.[0]).toMatchObject({ name: "app1" });

    show(app("app1", available, { imageChange: { state: ImageChange_State.DOWNLOADING } }));
    await vi.waitFor(async () => expect(await groups()).toEqual(["app1 Downloading"]));
    show(app("app1"));
    await vi.waitFor(async () => expect(await groups()).toEqual(["app1"]));
  });

  // What an earlier check found: only what is so still is shown before this
  // tab's own check answers.
  const EARLIER = [
    app("app1", { state: CURRENT }),
    app("app2", { state: UNKNOWN, error: "node-b didn't answer" }),
    app("app3", { state: UPDATE_AVAILABLE }),
    app("app4", { state: CURRENT }, { imageChange: { state: ImageChange_State.DOWNLOADING } }),
    app("app5", { state: CURRENT }, { imageChange: { state: ImageChange_State.FAILED, error: "node-b: no space left" } }),
  ];
  const STILL_SO = ["app1 app2", "app3 Update available Update app3", "app4 Downloading", "app5 Image not changed: node-b: no space left"];

  it("says nothing of an earlier check that may not be so now, until its own answers", async () => {
    const answer = held<ImagesServiceCheckResponse>();
    renderApps(EARLIER, { images: { check: () => answer.promise } });
    expect(await groups()).toEqual(STILL_SO);
    answer.resolve(create(ImagesServiceCheckResponseSchema));
    await vi.waitFor(async () =>
      expect((await groups()).slice(0, 2)).toEqual(["app1 Up to date", "app2 Unknown: node-b didn't answer"]),
    );
  });

  it("says nothing of an earlier check that may not be so now, once its own failed", async () => {
    renderApps(EARLIER, {
      images: {
        check: () => {
          throw new ConnectError("node-b didn't answer", Code.Unavailable);
        },
      },
    });
    await screen.findByRole("alert");
    expect(await groups()).toEqual(STILL_SO);
  });

  it("follows the view in the open dialog", async () => {
    const { show } = renderApps([app("app1", { state: UPDATE_AVAILABLE })]);
    await fireEvent.click(await screen.findByRole("button", { name: "Update app1" }));
    show(app("app1", { state: CURRENT }));
    expect(await within(screen.getByRole("dialog")).findByText("No update now")).toBeTruthy();
  });

  it("doesn't call a container on an older tag up to date beside the latest, but says what can't be told", async () => {
    const images = [
      { repository: "team/app", tag: "2.0", usedBy: ["app2"] },
      { repository: "team/app", tag: "1.0", usedBy: ["app1", "app3"] },
    ];
    const list = () => create(ImagesServiceListResponseSchema, { images });
    const unknown = app("app3", { state: UNKNOWN, error: "node-b didn't answer" });
    renderApps([app("app1", { state: CURRENT }), app("app2", { state: CURRENT }), unknown], { images: { list } });
    const users = await screen.findByRole("list", { name: "team/app:2.0 is used by" });
    await vi.waitFor(() =>
      expect(within(users).getAllByRole("listitem").map((g) => g.textContent?.trim())).toEqual([
        "app2 Up to date",
        "app1",
        "app3 Unknown: node-b didn't answer",
      ]),
    );
  });

  it("says why an update failed, and offers it again", async () => {
    const imageChange = { state: ImageChange_State.FAILED, error: "node-b: no space left" };
    renderApps([app("app1", { state: UPDATE_AVAILABLE }, { imageChange })]);
    expect(await groups()).toEqual(["app1 Image not changed: node-b: no space left Update available Update app1"]);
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
