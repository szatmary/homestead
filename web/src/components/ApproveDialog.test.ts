import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen } from "@testing-library/svelte";
import { describe, expect, it, vi } from "vitest";
import type { NodesServiceApproveRequest } from "../gen/homestead/v1/public_pb";
import { DiskEncryption, Priority } from "../gen/homestead/v1/records_pb";
import { createClients } from "../lib/api";
import { checkedNode } from "../lib/state.svelte";
import { forceClose, held, pressEscape, sentence } from "../testing/dialog";
import { fixtureTransport, PENDING_ID, pendingNode } from "../testing/fixtures";
import ApproveDialog from "./ApproveDialog.svelte";

const KEEPS = "mac-studio will keep a copy of the store and the key to the cluster's secrets on its disk.";
const PLAIN = "Its disk isn't encrypted: anyone who takes the disk can read them.";

function selectedText(select: HTMLElement): string | undefined {
  return (select as HTMLSelectElement).selectedOptions[0]?.textContent ?? undefined;
}

describe("ApproveDialog", () => {
  it("shows the join code and the server's default priority", () => {
    const { nodes } = createClients(fixtureTransport());
    render(ApproveDialog, { props: { node: checkedNode(pendingNode()), nodes, onclose: vi.fn() } });
    expect(screen.getByText("482913")).toBeTruthy();
    expect(selectedText(screen.getByLabelText("Priority"))).toBe("normal");
  });

  it("shows the disk's state", () => {
    const { nodes } = createClients(fixtureTransport());
    render(ApproveDialog, { props: { node: checkedNode(pendingNode()), nodes, onclose: vi.fn() } });
    expect(screen.getByText("Disk encryption: encrypted")).toBeTruthy();
  });

  it("says what Store CA keeps while it is on, and warns after it for a disk that isn't encrypted, or that it can't tell", async () => {
    const { nodes } = createClients(fixtureTransport());
    for (const diskEncryption of [DiskEncryption.NOT_ENCRYPTED, DiskEncryption.UNKNOWN]) {
      const node = checkedNode({ ...pendingNode(), diskEncryption, defaultPriority: Priority.NEVER });
      const { unmount } = render(ApproveDialog, { props: { node, nodes, onclose: vi.fn() } });
      expect(screen.queryByText(sentence(KEEPS))).toBeNull();
      expect(screen.queryByText(PLAIN)).toBeNull();
      await fireEvent.click(screen.getByRole("checkbox", { name: "Store CA" }));
      const keeps = screen.getByText(sentence(KEEPS));
      expect(keeps.compareDocumentPosition(screen.getByText(PLAIN)) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
      await fireEvent.click(screen.getByRole("checkbox", { name: "Store CA" }));
      expect(screen.queryByText(sentence(KEEPS))).toBeNull();
      expect(screen.queryByText(PLAIN)).toBeNull();
      unmount();
    }
  });

  it("says what Store CA keeps, with no warning, while it is on for a disk that is encrypted", () => {
    const { nodes } = createClients(fixtureTransport());
    render(ApproveDialog, { props: { node: checkedNode(pendingNode()), nodes, onclose: vi.fn() } });
    expect((screen.getByRole("checkbox", { name: "Store CA" }) as HTMLInputElement).checked).toBe(true);
    expect(screen.getByText(sentence(KEEPS))).toBeTruthy();
    expect(screen.queryByText(PLAIN)).toBeNull();
  });

  it("checks Store CA for the server's ranked default, and leaves it off for never", () => {
    const { nodes } = createClients(fixtureTransport());
    const { unmount } = render(ApproveDialog, { props: { node: checkedNode(pendingNode()), nodes, onclose: vi.fn() } });
    expect((screen.getByRole("checkbox", { name: "Store CA" }) as HTMLInputElement).checked).toBe(true);
    unmount();
    const pending = checkedNode(pendingNode());
    const laptop = checkedNode({ ...pending, facts: { ...pending.facts, battery: true }, defaultPriority: Priority.NEVER });
    render(ApproveDialog, { props: { node: laptop, nodes, onclose: vi.fn() } });
    expect((screen.getByRole("checkbox", { name: "Store CA" }) as HTMLInputElement).checked).toBe(false);
    expect(screen.queryByLabelText("Priority")).toBeNull();
    expect(screen.getByText(/has a battery/)).toBeTruthy();
  });

  it("approves with never when Store CA is off", async () => {
    const approve = vi.fn((_req: NodesServiceApproveRequest) => ({}));
    const { nodes } = createClients(fixtureTransport(undefined, { nodes: { approve } }));
    const onclose = vi.fn();
    render(ApproveDialog, { props: { node: checkedNode(pendingNode()), nodes, onclose } });
    await fireEvent.click(screen.getByRole("checkbox", { name: "Store CA" }));
    await fireEvent.click(screen.getByRole("button", { name: "Approve" }));
    await vi.waitFor(() => expect(onclose).toHaveBeenCalled());
    expect(approve.mock.calls[0]?.[0]).toMatchObject({ id: PENDING_ID, priority: Priority.NEVER });
  });

  it("turns Store CA on for a node whose default is off, at normal priority", async () => {
    const approve = vi.fn((_req: NodesServiceApproveRequest) => ({}));
    const { nodes } = createClients(fixtureTransport(undefined, { nodes: { approve } }));
    const onclose = vi.fn();
    const pending = checkedNode(pendingNode());
    render(ApproveDialog, { props: { node: checkedNode({ ...pending, defaultPriority: Priority.NEVER }), nodes, onclose } });
    await fireEvent.click(screen.getByRole("checkbox", { name: "Store CA" }));
    expect(selectedText(screen.getByLabelText("Priority"))).toBe("normal");
    await fireEvent.click(screen.getByRole("button", { name: "Approve" }));
    await vi.waitFor(() => expect(onclose).toHaveBeenCalled());
    expect(approve.mock.calls[0]?.[0]).toMatchObject({ priority: Priority.NORMAL });
  });

  it("approves with the priority the user chose, then closes", async () => {
    const approve = vi.fn((_req: NodesServiceApproveRequest) => ({}));
    const { nodes } = createClients(fixtureTransport(undefined, { nodes: { approve } }));
    const onclose = vi.fn();
    render(ApproveDialog, { props: { node: checkedNode(pendingNode()), nodes, onclose } });
    await fireEvent.change(screen.getByLabelText("Priority"), { target: { value: String(Priority.PREFER) } });
    await fireEvent.click(screen.getByRole("button", { name: "Approve" }));
    await vi.waitFor(() => expect(onclose).toHaveBeenCalled());
    expect(approve).toHaveBeenCalledTimes(1);
    expect(approve.mock.calls[0]?.[0]).toMatchObject({ id: PENDING_ID, priority: Priority.PREFER });
  });

  it("rejects, then closes", async () => {
    const reject = vi.fn(() => ({}));
    const { nodes } = createClients(fixtureTransport(undefined, { nodes: { reject } }));
    const onclose = vi.fn();
    render(ApproveDialog, { props: { node: checkedNode(pendingNode()), nodes, onclose } });
    await fireEvent.click(screen.getByRole("button", { name: "Reject" }));
    await vi.waitFor(() => expect(onclose).toHaveBeenCalled());
    expect(reject).toHaveBeenCalledTimes(1);
  });

  it("cannot be dismissed while its decision is on its way, and then shows the call's error", async () => {
    const answer = held<object>();
    const approve = vi.fn(() => answer.promise);
    const { nodes } = createClients(fixtureTransport(undefined, { nodes: { approve } }));
    const onclose = vi.fn();
    render(ApproveDialog, { props: { node: checkedNode(pendingNode()), nodes, onclose } });
    await fireEvent.click(screen.getByRole("button", { name: "Approve" }));
    await vi.waitFor(() => expect(approve).toHaveBeenCalled());

    const dialog = screen.getByRole("dialog", { name: "Approve mac-studio?" });
    expect(screen.getByRole("button", { name: "Approving…" })).toBeTruthy();
    for (const name of ["Cancel", "Reject", "Approving…"]) {
      expect((screen.getByRole("button", { name }) as HTMLButtonElement).disabled, name).toBe(true);
    }
    expect(pressEscape(dialog)).toBe(true);
    forceClose(dialog);
    expect((dialog as HTMLDialogElement).open).toBe(true);
    expect(onclose).not.toHaveBeenCalled();

    answer.reject(new ConnectError("node e1a3 is APPROVED", Code.NotFound));
    expect((await screen.findByRole("alert")).textContent).toBe(
      "This node is no longer waiting for approval. (node e1a3 is APPROVED)",
    );
    expect(onclose).not.toHaveBeenCalled();
    expect(pressEscape(dialog)).toBe(false);
    expect(onclose).toHaveBeenCalledTimes(1);
  });

  it("shows why approving failed, with the server's message, and stays open", async () => {
    const approve = () => {
      throw new ConnectError("node e1a3 is APPROVED", Code.NotFound);
    };
    const { nodes } = createClients(fixtureTransport(undefined, { nodes: { approve } }));
    const onclose = vi.fn();
    render(ApproveDialog, { props: { node: checkedNode(pendingNode()), nodes, onclose } });
    await fireEvent.click(screen.getByRole("button", { name: "Approve" }));
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe("This node is no longer waiting for approval. (node e1a3 is APPROVED)");
    expect(onclose).not.toHaveBeenCalled();
  });
});
