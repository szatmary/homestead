import { render, screen } from "@testing-library/svelte";
import { afterEach, describe, expect, it } from "vitest";
import App from "../App.svelte";
import { createClients } from "../lib/api";
import { fixtureTransport, fixtureUpdate, type FixtureOverrides } from "../testing/fixtures";

async function renderNodes(overrides: FixtureOverrides = {}): Promise<void> {
  location.hash = "#/nodes";
  render(App, { props: { clients: createClients(fixtureTransport(undefined, overrides)) } });
  await screen.findByRole("banner");
}

afterEach(() => {
  location.hash = "";
});

describe("Nodes", () => {
  it("has a page title, as the other pages have", async () => {
    await renderNodes();
    expect(screen.getByRole("heading", { level: 1, name: "Nodes" })).toBeTruthy();
  });

  it("heads its columns, with no Store CA: a node's box is on its page", async () => {
    await renderNodes();
    const head = screen.getByText("Disk encryption").parentElement;
    expect([...(head?.children ?? [])].map((c) => c.textContent)).toEqual([
      "",
      "Name",
      "Role",
      "Version",
      "Disk encryption",
      "CPU",
      "Memory",
      "Disk use",
      "GPU",
    ]);
    expect(screen.queryByRole("checkbox", { name: "Store CA" })).toBeNull();
  });

  it("shows a newer release of Homestead", async () => {
    await renderNodes({ updates: { status: () => ({ status: fixtureUpdate("available") }) } });
    expect(await screen.findByText("v0.2.0 available")).toBeTruthy();
  });

  it("lists every approved node, one row each, its name a link to its page", async () => {
    await renderNodes();
    const links = screen.getAllByRole("link").filter((a) => a.getAttribute("href")?.startsWith("#/nodes/"));
    expect(links).toHaveLength(3);
  });
});
