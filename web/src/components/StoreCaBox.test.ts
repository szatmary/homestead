import { create } from "@bufbuild/protobuf";
import { fireEvent, render, screen } from "@testing-library/svelte";
import { describe, expect, it } from "vitest";
import { DoctorCheckSchema } from "../gen/homestead/v1/public_pb";
import { createClients } from "../lib/api";
import { checkedNode } from "../lib/state.svelte";
import { eligibleNode, fixtureTransport, offlineWorkerNode } from "../testing/fixtures";
import StoreCaBox from "./StoreCaBox.svelte";

const podman = (ok: boolean) =>
  create(
    DoctorCheckSchema,
    ok ? { name: "Podman", ok, found: "5.4.2" } : { name: "Podman", found: "not installed", fix: "sudo homestead fix" },
  );

function renderBox(node: ReturnType<typeof checkedNode>) {
  const { nodes } = createClients(fixtureTransport());
  render(StoreCaBox, { props: { node, nodes, id: "store-ca" } });
  return screen.getByRole("checkbox", { name: "Store CA" }) as HTMLInputElement;
}

describe("StoreCaBox", () => {
  it("greys out the box of a worker whose Podman doesn't work, saying it needs Podman", () => {
    const box = renderBox(checkedNode({ ...offlineWorkerNode(), checks: [podman(false)] }));
    expect(box.disabled).toBe(true);
    expect(box.checked).toBe(false);
    expect(screen.getByText("needs Podman")).toBeTruthy();
  });

  it("greys out the box of a worker that reports no Podman check", () => {
    const box = renderBox(checkedNode({ ...offlineWorkerNode(), checks: [] }));
    expect(box.disabled).toBe(true);
    expect(screen.getByText("needs Podman")).toBeTruthy();
  });

  it("offers the box of a worker whose Podman works", async () => {
    const box = renderBox(checkedNode({ ...offlineWorkerNode(), checks: [podman(true)] }));
    expect(box.disabled).toBe(false);
    expect(screen.queryByText("needs Podman")).toBeNull();
    await fireEvent.click(box);
    expect(screen.getByRole("dialog", { name: "Store the CA on pi-attic?" })).toBeTruthy();
  });

  it("leaves the box of a node that stores the CA on, whatever its Podman, so it can be turned off", () => {
    const box = renderBox(checkedNode({ ...eligibleNode(), checks: [podman(false)] }));
    expect(box.disabled).toBe(false);
    expect(box.checked).toBe(true);
    expect(screen.queryByText("needs Podman")).toBeNull();
  });

  it("labels the box Store CA", () => {
    renderBox(checkedNode(eligibleNode()));
    expect(screen.getByText("Store CA").tagName).toBe("LABEL");
  });
});
