import { render, screen } from "@testing-library/svelte";
import { afterEach, describe, expect, it } from "vitest";
import App from "../App.svelte";
import { createClients } from "../lib/api";
import { fixtureTransport } from "../testing/fixtures";

async function renderNodes(): Promise<void> {
  location.hash = "#/nodes";
  render(App, { props: { clients: createClients(fixtureTransport()) } });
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

  it("heads the encryption column Disk encryption, beside Store CA", async () => {
    await renderNodes();
    const heading = screen.getByText("Disk encryption");
    expect(heading.nextElementSibling?.textContent).toBe("Store CA");
    expect(screen.queryByText("Disk")).toBeNull();
  });

  it("lists every approved node, one row each", async () => {
    await renderNodes();
    expect(screen.getAllByRole("checkbox", { name: "Store CA" })).toHaveLength(3);
  });
});
