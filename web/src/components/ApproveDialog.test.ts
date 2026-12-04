import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen } from "@testing-library/svelte";
import { describe, expect, it, vi } from "vitest";
import type { NodesServiceApproveRequest } from "../gen/homestead/v1/public_pb";
import { Priority } from "../gen/homestead/v1/records_pb";
import { createClients } from "../lib/api";
import { checkedNode } from "../lib/state.svelte";
import { fixtureTransport, PENDING_ID, pendingNode } from "../testing/fixtures";
import ApproveDialog from "./ApproveDialog.svelte";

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

  it("offers never first for a machine with a battery, as the server says", () => {
    const { nodes } = createClients(fixtureTransport());
    const pending = checkedNode(pendingNode());
    const laptop = checkedNode({ ...pending, facts: { ...pending.facts, battery: true }, defaultPriority: Priority.NEVER });
    render(ApproveDialog, { props: { node: laptop, nodes, onclose: vi.fn() } });
    expect(selectedText(screen.getByLabelText("Priority"))).toBe("never");
    expect(screen.getByText(/has a battery/)).toBeTruthy();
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

  it("holds every button while the decision is on its way", async () => {
    let answer: (() => void) | undefined;
    const approve = () => new Promise<object>((resolve) => (answer = () => resolve({})));
    const { nodes } = createClients(fixtureTransport(undefined, { nodes: { approve } }));
    const onclose = vi.fn();
    render(ApproveDialog, { props: { node: checkedNode(pendingNode()), nodes, onclose } });
    await fireEvent.click(screen.getByRole("button", { name: "Approve" }));
    await vi.waitFor(() => expect(answer).toBeDefined());
    for (const name of ["Cancel", "Reject", "Approve"]) {
      expect((screen.getByRole("button", { name }) as HTMLButtonElement).disabled, name).toBe(true);
    }
    answer?.();
    await vi.waitFor(() => expect(onclose).toHaveBeenCalled());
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
