import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen } from "@testing-library/svelte";
import { describe, expect, it, vi } from "vitest";
import type { NodesServiceUpdateRequest } from "../gen/homestead/v1/public_pb";
import { DiskEncryption, Priority } from "../gen/homestead/v1/records_pb";
import { createClients } from "../lib/api";
import { checkedNode } from "../lib/state.svelte";
import { sentence } from "../testing/dialog";
import { eligibleNode, fixtureTransport, leaderNode, offlineWorkerNode, WORKER_ID } from "../testing/fixtures";
import StoreCaDialog from "./StoreCaDialog.svelte";

const SENTENCE = "At least one node must store the CA: turn it on for another node first.";
const WIRE = `daemon: node 8b4d2f6a is the only APPROVED node whose priority is not NEVER: the last leader-eligible node cannot be demoted or removed. ${SENTENCE}`;
const KEEPS = "pi-attic will keep a copy of the store and the key to the cluster's secrets on its disk.";
const PLAIN = "Its disk isn't encrypted: anyone who takes the disk can read them.";
const DELETES = "pi-garage will delete its copy of the store, and stop being able to lead.";

function props(node: ReturnType<typeof checkedNode>, update?: (req: NodesServiceUpdateRequest) => { confirmed: boolean }) {
  const { nodes } = createClients(fixtureTransport(undefined, { nodes: update ? { update } : {} }));
  return { node, nodes, onclose: vi.fn() };
}

const worker = (diskEncryption: DiskEncryption) => checkedNode({ ...offlineWorkerNode(), diskEncryption });

describe("StoreCaDialog", () => {
  it("says what turning it on does, and adds the disk's state when the disk isn't encrypted", () => {
    render(StoreCaDialog, { props: props(worker(DiskEncryption.NOT_ENCRYPTED)) });
    expect(screen.getByText(sentence(KEEPS))).toBeTruthy();
    expect(screen.getByText(sentence(PLAIN))).toBeTruthy();
  });

  it("adds the same sentence when it can't tell, which counts as not encrypted", () => {
    render(StoreCaDialog, { props: props(worker(DiskEncryption.UNKNOWN)) });
    expect(screen.getByText(sentence(PLAIN))).toBeTruthy();
  });

  it("says only the first sentence when the disk is encrypted", () => {
    render(StoreCaDialog, { props: props(worker(DiskEncryption.ENCRYPTED)) });
    expect(screen.getByText(sentence(KEEPS))).toBeTruthy();
    expect(screen.queryByText(sentence(PLAIN))).toBeNull();
  });

  it("says what turning it off does", () => {
    render(StoreCaDialog, { props: props(checkedNode(eligibleNode())) });
    expect(screen.getByText(sentence(DELETES))).toBeTruthy();
    expect(screen.queryByText(sentence(KEEPS))).toBeNull();
  });

  it("turns it on at normal priority, then closes", async () => {
    const update = vi.fn((_req: NodesServiceUpdateRequest) => ({ confirmed: true }));
    const p = props(worker(DiskEncryption.ENCRYPTED), update);
    render(StoreCaDialog, { props: p });
    await fireEvent.click(screen.getByRole("button", { name: "Turn on" }));
    await vi.waitFor(() => expect(p.onclose).toHaveBeenCalled());
    expect(update.mock.calls[0]?.[0]).toMatchObject({ id: WORKER_ID, priority: Priority.NORMAL });
  });

  it("turns it off at never, then closes", async () => {
    const update = vi.fn((_req: NodesServiceUpdateRequest) => ({ confirmed: true }));
    const p = props(checkedNode(leaderNode()), update);
    render(StoreCaDialog, { props: p });
    await fireEvent.click(screen.getByRole("button", { name: "Turn off" }));
    await vi.waitFor(() => expect(p.onclose).toHaveBeenCalled());
    expect(update.mock.calls[0]?.[0].priority).toBe(Priority.NEVER);
  });

  it("says when the change waits for another node to confirm it", async () => {
    const p = props(checkedNode(leaderNode()), () => ({ confirmed: false }));
    render(StoreCaDialog, { props: p });
    await fireEvent.click(screen.getByRole("button", { name: "Turn off" }));
    expect(await screen.findByRole("status")).toBeTruthy();
    expect(p.onclose).not.toHaveBeenCalled();
    await fireEvent.click(screen.getByRole("button", { name: "Close" }));
    expect(p.onclose).toHaveBeenCalledTimes(1);
  });

  it("says a refusal to turn it on for want of Podman in a few words, with the server's message", async () => {
    const wire = "daemon: update node 8b4d2f6a: needs Podman: Podman not installed; fix: sudo homestead fix";
    const update = () => {
      throw new ConnectError(wire, Code.FailedPrecondition);
    };
    render(StoreCaDialog, { props: props(worker(DiskEncryption.ENCRYPTED), update) });
    await fireEvent.click(screen.getByRole("button", { name: "Turn on" }));
    expect((await screen.findByRole("alert")).textContent).toBe(`Needs Podman. (${wire})`);
  });

  it("shows the refusal to turn off the last node that stores the CA", async () => {
    const update = () => {
      throw new ConnectError(WIRE, Code.FailedPrecondition);
    };
    render(StoreCaDialog, { props: props(checkedNode(leaderNode()), update) });
    await fireEvent.click(screen.getByRole("button", { name: "Turn off" }));
    expect((await screen.findByRole("alert")).textContent).toBe(SENTENCE);
    expect(screen.getByRole("dialog").textContent?.split(SENTENCE)).toHaveLength(2);
  });
});
