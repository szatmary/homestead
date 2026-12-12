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
import { fixtureTransport, viewThenHold, type FixtureOverrides } from "../testing/fixtures";

const MEDIA = create(ShareSchema, {
  id: "2b8f4d6a-9c1e-4a3b-8d5f-7e9a1c3b5d70",
  name: "Media",
  machine: "nas.example",
  share: "media",
  user: "alice",
});
const PHOTOS = create(ShareSchema, {
  id: "9e1c3a5b-7d2f-4b6e-a8c0-2d4f6a8b0c19",
  name: "Photos",
  machine: "192.0.2.10",
  share: "photos",
  user: "bob",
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

// passwordHint returns the text the password box is described by.
function passwordHint(): string | null {
  const id = box("Password").getAttribute("aria-describedby");
  return id === null ? null : (document.getElementById(id)?.textContent ?? null);
}

afterEach(() => {
  location.hash = "";
});

describe("Storage", () => {
  it("says when there are no shares", async () => {
    renderStorage(create(WorkloadsViewSchema, {}));
    expect(await screen.findByText("No shares yet.")).toBeTruthy();
  });

  it("says what shares are for, and names SMB only in the Add dialog's title", async () => {
    renderStorage(create(WorkloadsViewSchema, { shares: [MEDIA] }));
    expect(await screen.findByText("Shares on a NAS or Mac")).toBeTruthy();
    expect(document.body.textContent).not.toContain("SMB");
    await fireEvent.click(screen.getByRole("button", { name: "Add a share" }));
    expect(within(dialog()).getByRole("heading", { name: "Add an SMB share" })).toBeTruthy();
  });

  it("gives the column of buttons a header, which only a screen reader reads", async () => {
    renderStorage(create(WorkloadsViewSchema, { shares: [MEDIA] }));
    const headers = await screen.findAllByRole("columnheader");
    expect(headers.map((h) => h.textContent)).toEqual(["Name", "Where", "User", "Used by", "Actions"]);
    expect(headers[4]?.querySelector(".visually-hidden")?.textContent).toBe("Actions");
  });

  it("lists each share with where it is and its user", async () => {
    renderStorage(create(WorkloadsViewSchema, { shares: [MEDIA, PHOTOS] }));
    const rows = (await screen.findAllByRole("row")).slice(1);
    expect(rows.map((r) => [...r.querySelectorAll("td")].slice(0, 3).map((c) => c.textContent))).toEqual([
      ["Media", "nas.example/media", "alice"],
      ["Photos", "192.0.2.10/photos", "bob"],
    ]);
  });

  it("adds a share, which the cluster tests as it saves it", async () => {
    const save = vi.fn((_req: SharesServiceSaveRequest) => ({ id: MEDIA.id }));
    renderStorage(create(WorkloadsViewSchema, {}), { save });
    await fireEvent.click(await screen.findByRole("button", { name: "Add a share" }));
    expect(passwordHint()).toBeNull();
    await fireEvent.input(box("Name"), { target: { value: "Media" } });
    await fireEvent.input(box("Computer name or address"), { target: { value: "nas.example" } });
    await fireEvent.input(box("Shared folder name"), { target: { value: "media" } });
    await fireEvent.input(box("User"), { target: { value: "alice" } });
    await fireEvent.input(box("Password"), { target: { value: "pw" } });
    await fireEvent.click(within(dialog()).getByRole("button", { name: "Save" }));
    await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(save.mock.calls[0]?.[0]).toMatchObject({
      id: "",
      name: "Media",
      machine: "nas.example",
      share: "media",
      user: "alice",
      password: "pw",
    });
  });

  it("keeps the dialog open on a share that fails its test, saying why", async () => {
    renderStorage(create(WorkloadsViewSchema, {}), {
      save: () => {
        throw new ConnectError("wrong user or password", Code.FailedPrecondition);
      },
    });
    await fireEvent.click(await screen.findByRole("button", { name: "Add a share" }));
    await fireEvent.click(within(dialog()).getByRole("button", { name: "Save" }));
    expect(await within(dialog()).findByText("wrong user or password")).toBeTruthy();
  });

  it("edits a share, with its password left empty to keep it", async () => {
    const save = vi.fn((_req: SharesServiceSaveRequest) => ({ id: MEDIA.id }));
    renderStorage(create(WorkloadsViewSchema, { shares: [MEDIA] }), { save });
    await fireEvent.click(await screen.findByRole("button", { name: "Edit Media" }));
    expect(box("Computer name or address").value).toBe("nas.example");
    expect(box("Password").value).toBe("");
    expect(passwordHint()).toBe("Empty keeps it");
    await fireEvent.input(box("Shared folder name"), { target: { value: "films" } });
    expect(passwordHint()).toBe("Empty keeps it");
    await fireEvent.click(within(dialog()).getByRole("button", { name: "Save" }));
    await vi.waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0]?.[0]).toMatchObject({ id: MEDIA.id, name: "Media", share: "films", password: "" });
  });

  it("asks for the password again for another computer or user", async () => {
    renderStorage(create(WorkloadsViewSchema, { shares: [MEDIA] }));
    await fireEvent.click(await screen.findByRole("button", { name: "Edit Media" }));
    await fireEvent.input(box("Computer name or address"), { target: { value: "192.0.2.20" } });
    expect(passwordHint()).toBe("Password needed");
    await fireEvent.input(box("Computer name or address"), { target: { value: "nas.example" } });
    await fireEvent.input(box("User"), { target: { value: "bob" } });
    expect(passwordHint()).toBe("Password needed");
  });

  it("shows the containers that use a share, which can't be removed then, and each node's problem", async () => {
    const used = create(ShareSchema, {
      id: MEDIA.id,
      name: "Media",
      machine: "nas.example",
      share: "media",
      user: "alice",
      usedBy: ["jellyfin", "sonarr"],
      problems: [{ nodeId: "1", nodeName: "hub1", problem: "wrong user or password" }],
    });
    renderStorage(create(WorkloadsViewSchema, { shares: [used] }));
    const rows = (await screen.findAllByRole("row")).slice(1);
    expect(rows[0]?.querySelectorAll("td")[3]?.textContent).toBe("jellyfin, sonarr");
    expect(rows[1]?.textContent).toBe("hub1: wrong user or password");
    const remove = screen.getByRole("button", { name: "Remove Media" }) as HTMLButtonElement;
    expect(remove.disabled).toBe(true);
    // Why it can't be removed is on the page, and is the button's description.
    expect(screen.getByRole("button", { name: "Remove Media", description: "Used by jellyfin, sonarr" })).toBe(remove);
  });

  it("removes a share once asked", async () => {
    const remove = vi.fn((_req: SharesServiceRemoveRequest) => ({}));
    renderStorage(create(WorkloadsViewSchema, { shares: [MEDIA] }), { remove });
    await fireEvent.click(await screen.findByRole("button", { name: "Remove Media" }));
    expect(within(dialog()).getByText("The files on the share stay.")).toBeTruthy();
    await fireEvent.click(within(dialog()).getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(remove.mock.calls[0]?.[0].id).toBe(MEDIA.id);
  });
});
