import { create } from "@bufbuild/protobuf";
import { fireEvent, render, screen } from "@testing-library/svelte";
import { describe, expect, it, vi } from "vitest";
import { WorkloadFieldsSchema, WorkloadSecretFileSchema } from "../gen/homestead/v1/public_pb";
import { Failover, WorkloadState } from "../gen/homestead/v1/records_pb";
import { createClients } from "../lib/api";
import type { HeldWorkload } from "../lib/workloads.svelte";
import { fixtureTransport } from "../testing/fixtures";
import { container } from "../testing/workloads";
import RemoveWorkloadDialog from "./RemoveWorkloadDialog.svelte";

const BOX = "Also delete its folders and secrets";

function held(withFolders: boolean, cluster: string[] = [], secret = ""): HeldWorkload {
  const fields = create(WorkloadFieldsSchema, {
    image: "nginx",
    copies: 1,
    failover: Failover.MOVE,
    local: withFolders ? ["/data"] : [],
    cluster,
    environment: [
      { key: "TZ", value: "Europe/London" },
      ...(secret === "" ? [] : [{ key: "CLAIM_TOKEN", secret }]),
    ],
  });
  return { ...container("web", "nginx", [WorkloadState.RUNNING], { fields }), fields };
}

function props(workload: HeldWorkload, remove = vi.fn((_req: { name: string; deleteData: boolean }) => ({}))) {
  const { workloads } = createClients(fixtureTransport(undefined, { workloads: { remove } }));
  return { workload, workloads, onclose: vi.fn(), onremoved: vi.fn(), remove };
}

describe("RemoveWorkloadDialog", () => {
  it("offers no box without folders or secrets, a plain variable being none", () => {
    render(RemoveWorkloadDialog, { props: props(held(false)) });
    expect(screen.queryByRole("checkbox")).toBeNull();
  });

  it("offers an unticked box, and sends deleteData false", async () => {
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

  it("offers the box for a container with Cluster folders only, whose copies it deletes", async () => {
    const p = props(held(false, ["/config"]));
    render(RemoveWorkloadDialog, { props: p });
    await fireEvent.click(screen.getByRole("checkbox", { name: BOX }));
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(p.onremoved).toHaveBeenCalled());
    expect(p.remove.mock.calls[0]?.[0]).toMatchObject({ name: "web", deleteData: true });
  });

  it("offers the box for a container with secrets only, whose secrets it deletes", async () => {
    const p = props(held(false, [], "web/CLAIM_TOKEN"));
    render(RemoveWorkloadDialog, { props: p });
    await fireEvent.click(screen.getByRole("checkbox", { name: BOX }));
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(p.onremoved).toHaveBeenCalled());
    expect(p.remove.mock.calls[0]?.[0]).toMatchObject({ name: "web", deleteData: true });
  });

  it("offers the box for a container with secret files only, whose secrets it deletes", async () => {
    const workload = held(false);
    workload.fields.secretFiles = [create(WorkloadSecretFileSchema, { path: "/etc/app/key", secret: "web/key", mode: 0o400 })];
    const p = props(workload);
    render(RemoveWorkloadDialog, { props: p });
    await fireEvent.click(screen.getByRole("checkbox", { name: BOX }));
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(p.onremoved).toHaveBeenCalled());
    expect(p.remove.mock.calls[0]?.[0]).toMatchObject({ name: "web", deleteData: true });
  });

  it("sends no deleteData for a container without folders or secrets", async () => {
    const p = props(held(false));
    render(RemoveWorkloadDialog, { props: p });
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(p.onremoved).toHaveBeenCalled());
    expect(p.remove.mock.calls[0]?.[0]).toMatchObject({ name: "web", deleteData: false });
  });
});
