import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import { describe, expect, it, vi } from "vitest";
import { type UpdatesServiceStartRequest, type UpdateStatus, UpdateStatusSchema } from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import { fixtureTransport, fixtureUpdate, type FixtureOverrides } from "../testing/fixtures";
import UpdateBanner from "./UpdateBanner.svelte";

function renderBanner(status: UpdateStatus, more: FixtureOverrides["updates"] = {}) {
  const asked = vi.fn(() => ({ status }));
  const transport = fixtureTransport(undefined, { updates: { status: asked, ...more } });
  render(UpdateBanner, { props: { updates: createClients(transport).updates } });
  return asked;
}

const banner = () => screen.findByRole("region", { name: "Homestead update" });

// The text of each node's row.
const rows = (region: HTMLElement): string[] =>
  within(region)
    .getAllByRole("listitem")
    .map((li) => li.textContent?.replace(/\s+/g, " ").trim() ?? "");

describe("UpdateBanner", () => {
  it("shows nothing when there is nothing to say, and never checks by itself", async () => {
    const check = vi.fn(() => ({}));
    const asked = renderBanner(create(UpdateStatusSchema, { newest: "v0.2.0" }), { check });
    await waitFor(() => expect(asked).toHaveBeenCalled());
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.queryByRole("region")).toBeNull();
    expect(screen.queryByRole("button")).toBeNull();
    expect(check).not.toHaveBeenCalled();
  });

  it("shows nothing of an update that is done everywhere", async () => {
    const asked = renderBanner(fixtureUpdate("done"));
    await waitFor(() => expect(asked).toHaveBeenCalled());
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.queryByRole("region")).toBeNull();
  });

  it("names the release it offers while another waits for a node", async () => {
    renderBanner(fixtureUpdate("newer"));
    const region = await banner();
    expect(within(region).getByText("v0.2.0 installed, but for pi-attic (off); v0.2.1 available")).toBeTruthy();
    await fireEvent.click(within(region).getByRole("button", { name: "Update" }));
    expect(screen.getByRole("dialog", { name: "Update Homestead to v0.2.1?" })).toBeTruthy();
  });

  it("shows a check that failed", async () => {
    renderBanner(fixtureUpdate("failed-check"));
    const region = await banner();
    expect(within(region).getByText("update check failed: can't reach the releases")).toBeTruthy();
    expect(within(region).queryByRole("button")).toBeNull();
  });

  it("offers a release, and asks before it starts", async () => {
    const start = vi.fn((_req: UpdatesServiceStartRequest) => ({ status: fixtureUpdate("running") }));
    renderBanner(fixtureUpdate("available"), { start });
    const region = await banner();
    expect(within(region).getByText("v0.2.0 available")).toBeTruthy();
    expect(within(region).queryByRole("list")).toBeNull();
    expect(within(region).queryByRole("button", { name: "Stop" })).toBeNull();

    await fireEvent.click(within(region).getByRole("button", { name: "Update" }));
    const dialog = screen.getByRole("dialog", { name: "Update Homestead to v0.2.0?" });
    await fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(start).not.toHaveBeenCalled();

    await fireEvent.click(within(region).getByRole("button", { name: "Update" }));
    await fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Update" }));
    expect(await within(region).findByText("v0.2.0 installing")).toBeTruthy();
    expect(start.mock.calls.map(([req]) => req.version)).toEqual(["v0.2.0"]);
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("says in the dialog why an update didn't start", async () => {
    renderBanner(fixtureUpdate("available"), {
      start: () => {
        throw new ConnectError("no answer from github.com", Code.Unavailable);
      },
    });
    await fireEvent.click(await screen.findByRole("button", { name: "Update" }));
    await fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Update" }));
    expect((await screen.findByRole("alert")).textContent).toBe("Can't update now. (no answer from github.com)");
  });

  it("shows each node while an update runs, and stops it", async () => {
    const stop = vi.fn(() => ({ status: create(UpdateStatusSchema, { summary: "v0.2.0 stopped by hand" }) }));
    renderBanner(fixtureUpdate("running"), { stop });
    const region = await banner();
    expect(rows(region)).toEqual(["nuc-office waiting", "pi-attic off", "pi-garage done"]);
    expect(within(region).queryByRole("button", { name: "Update" })).toBeNull();
    await fireEvent.click(within(region).getByRole("button", { name: "Stop" }));
    expect(await within(region).findByText("v0.2.0 stopped by hand")).toBeTruthy();
    expect(stop).toHaveBeenCalledOnce();
  });

  it("shows why an update stopped, and offers it again", async () => {
    renderBanner(fixtureUpdate("stopped"));
    const region = await banner();
    expect(within(region).getByText("v0.2.0 stopped: nuc-office: disk full")).toBeTruthy();
    expect(rows(region)).toEqual(["nuc-office failed: disk full", "pi-attic off", "pi-garage done"]);
    expect(within(region).getByRole("button", { name: "Update" })).toBeTruthy();
  });

  it("greys out an update that can't start, and says why", async () => {
    renderBanner(create(UpdateStatusSchema, { ...fixtureUpdate("available"), offer: "", blocked: "update pi-garage first" }));
    const region = await banner();
    expect(within(region).getByRole<HTMLButtonElement>("button", { name: "Update" }).disabled).toBe(true);
    expect(within(region).getByText("update pi-garage first")).toBeTruthy();
  });

  it.each(["available", "running", "stopped"] as const)("has no button for who may only read: %s", async (state) => {
    renderBanner(create(UpdateStatusSchema, { ...fixtureUpdate(state), offer: "", canStop: false }));
    expect(within(await banner()).queryByRole("button")).toBeNull();
  });
});
