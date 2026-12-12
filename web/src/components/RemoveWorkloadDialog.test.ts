import { create } from "@bufbuild/protobuf";
import { fireEvent, render, screen } from "@testing-library/svelte";
import { describe, expect, it, vi } from "vitest";
import { WorkloadFieldsSchema } from "../gen/homestead/v1/public_pb";
import { Failover, WorkloadState } from "../gen/homestead/v1/records_pb";
import { createClients } from "../lib/api";
import type { HeldWorkload } from "../lib/workloads.svelte";
import { fixtureTransport } from "../testing/fixtures";
import { container } from "../testing/workloads";
import RemoveWorkloadDialog from "./RemoveWorkloadDialog.svelte";

const BOX = "Also delete its stored data on pi-garage";

function held(paired: boolean): HeldWorkload {
  const fields = create(WorkloadFieldsSchema, {
    image: "nginx",
    copies: 1,
    failover: Failover.MOVE,
    pairedPaths: paired ? ["/data"] : [],
    pairedNode: paired ? "node-id" : "",
  });
  return { ...container("web", "nginx", [WorkloadState.RUNNING], { fields }), fields };
}

function props(workload: HeldWorkload, remove = vi.fn((_req: { name: string; deleteData: boolean }) => ({}))) {
  const { workloads } = createClients(fixtureTransport(undefined, { workloads: { remove } }));
  return { workload, storageNode: workload.fields.pairedPaths.length > 0 ? "pi-garage" : undefined, workloads, onclose: vi.fn(), onremoved: vi.fn(), remove };
}

describe("RemoveWorkloadDialog", () => {
  it("offers no box to delete data without paired storage", () => {
    render(RemoveWorkloadDialog, { props: props(held(false)) });
    expect(screen.queryByRole("checkbox")).toBeNull();
  });

  it("offers an unticked box naming the storage node, and sends deleteData false", async () => {
    const p = props(held(true));
    render(RemoveWorkloadDialog, { props: p });
    const box = screen.getByRole("checkbox", { name: BOX }) as HTMLInputElement;
    expect(box.checked).toBe(false);
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(p.onremoved).toHaveBeenCalled());
    expect(p.remove.mock.calls[0]?.[0]).toMatchObject({ name: "web", deleteData: false });
  });

  it("sends deleteData true once the box is ticked", async () => {
    const p = props(held(true));
    render(RemoveWorkloadDialog, { props: p });
    await fireEvent.click(screen.getByRole("checkbox", { name: BOX }));
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(p.onremoved).toHaveBeenCalled());
    expect(p.remove.mock.calls[0]?.[0]).toMatchObject({ name: "web", deleteData: true });
  });

  it("sends no deleteData for a container without paired storage", async () => {
    const p = props(held(false));
    render(RemoveWorkloadDialog, { props: p });
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(p.onremoved).toHaveBeenCalled());
    expect(p.remove.mock.calls[0]?.[0]).toMatchObject({ name: "web", deleteData: false });
  });
});
