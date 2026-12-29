import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen } from "@testing-library/svelte";
import { describe, expect, it, vi } from "vitest";
import { NotMovedSchema } from "../gen/homestead/v1/public_pb";
import { createClients, REMOVE_TIMEOUT_MS } from "../lib/api";
import { checkedNode } from "../lib/state.svelte";
import { forceClose, held, pressEscape } from "../testing/dialog";
import { eligibleNode, fixtureTransport, leaderNode, offlineWorkerNode } from "../testing/fixtures";
import RemoveDialog from "./RemoveDialog.svelte";

const UNCONFIRMED =
  "The removal is recorded and waiting for another node to confirm it. It finishes on its own; you do not need to try again.";
const SECRETS = /still knows every secret value/;
const CA_KEY = /still knows the CA key/;

function props(node = checkedNode(eligibleNode()), remove?: () => { confirmed: boolean }) {
  const { nodes } = createClients(fixtureTransport(undefined, { nodes: remove ? { remove } : {} }));
  return { node, nodes, onclose: vi.fn(), onremoved: vi.fn() };
}

describe("RemoveDialog", () => {
  it("states the two warnings of spec §12 for a leader-eligible node", () => {
    render(RemoveDialog, { props: props(checkedNode(eligibleNode())) });
    expect(screen.getByText(SECRETS)).toBeTruthy();
    expect(screen.getByText(CA_KEY)).toBeTruthy();
  });

  it("does not state them for a worker", () => {
    render(RemoveDialog, { props: props(checkedNode(offlineWorkerNode())) });
    expect(screen.queryByText(SECRETS)).toBeNull();
    expect(screen.queryByText(CA_KEY)).toBeNull();
  });

  it("says that removing the leader hands off first", () => {
    render(RemoveDialog, { props: props(checkedNode(leaderNode())) });
    expect(screen.getByText(/hands off to another leader-eligible node first/)).toBeTruthy();
  });

  it("reports a confirmed removal and closes", async () => {
    const p = props(checkedNode(offlineWorkerNode()), () => ({ confirmed: true }));
    render(RemoveDialog, { props: p });
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(p.onremoved).toHaveBeenCalled());
    expect(p.onclose).toHaveBeenCalled();
  });

  it("says when the removal is recorded but waits for another node to confirm it", async () => {
    const p = props(checkedNode(leaderNode()), () => ({ confirmed: false }));
    render(RemoveDialog, { props: p });
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    expect(await screen.findByText(UNCONFIRMED)).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Remove" })).toBeNull();
    expect(p.onremoved).not.toHaveBeenCalled();
  });

  it("cannot be dismissed while removing, and then says the removal waits for confirmation", async () => {
    const answer = held<{ confirmed: boolean }>();
    const remove = vi.fn(() => answer.promise);
    const { nodes } = createClients(fixtureTransport(undefined, { nodes: { remove } }));
    const p = { node: checkedNode(leaderNode()), nodes, onclose: vi.fn(), onremoved: vi.fn() };
    render(RemoveDialog, { props: p });
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(remove).toHaveBeenCalled());

    const dialog = screen.getByRole("dialog", { name: "Remove nuc-office?" });
    for (const name of ["Cancel", "Removing…"]) {
      expect((screen.getByRole("button", { name }) as HTMLButtonElement).disabled, name).toBe(true);
    }
    expect(pressEscape(dialog)).toBe(true);
    forceClose(dialog);
    expect((dialog as HTMLDialogElement).open).toBe(true);

    answer.resolve({ confirmed: false });
    expect(await screen.findByText(UNCONFIRMED)).toBeTruthy();
    expect(p.onclose).not.toHaveBeenCalled();
    expect(p.onremoved).not.toHaveBeenCalled();
    await fireEvent.click(screen.getByRole("button", { name: "Close" }));
    expect(p.onclose).toHaveBeenCalledTimes(1);
  });

  it("cannot be dismissed while removing, and then shows the call's error", async () => {
    const answer = held<{ confirmed: boolean }>();
    const remove = vi.fn(() => answer.promise);
    const { nodes } = createClients(fixtureTransport(undefined, { nodes: { remove } }));
    const p = { node: checkedNode(leaderNode()), nodes, onclose: vi.fn(), onremoved: vi.fn() };
    render(RemoveDialog, { props: p });
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(remove).toHaveBeenCalled());
    expect(pressEscape(screen.getByRole("dialog"))).toBe(true);

    answer.reject(new ConnectError("hand-off timed out", Code.Aborted));
    expect((await screen.findByRole("alert")).textContent).toBe(
      "The leader's hand-off timed out: not removed. You can try again. (hand-off timed out)",
    );
    expect(screen.queryByRole("button", { name: "Remove anyway" })).toBeNull();
    expect(screen.getByRole("button", { name: "Remove" })).toBeTruthy();
    expect(p.onclose).not.toHaveBeenCalled();
  });

  it("does nothing with an answer that arrives once the page has taken it away, as when the session ends", async () => {
    const answer = held<{ confirmed: boolean }>();
    const remove = vi.fn(() => answer.promise);
    const { nodes } = createClients(fixtureTransport(undefined, { nodes: { remove } }));
    const p = { node: checkedNode(leaderNode()), nodes, onclose: vi.fn(), onremoved: vi.fn() };
    const { unmount } = render(RemoveDialog, { props: p });
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(remove).toHaveBeenCalled());
    unmount();
    // Acting on it would throw, as the dialog is gone: vitest fails the run
    // on the unhandled rejection.
    answer.resolve({ confirmed: true });
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(p.onremoved).not.toHaveBeenCalled();
  });

  it("waits for the charge of the node's Cluster folders to move first, then removes it", async () => {
    let asked: { force: boolean; timeoutMs: number | undefined } | undefined;
    const { nodes } = createClients(
      fixtureTransport(undefined, {
        nodes: {
          remove: (req, ctx) => {
            asked = { force: req.force, timeoutMs: ctx.timeoutMs() };
            return { confirmed: true };
          },
        },
      }),
    );
    const p = { node: checkedNode(offlineWorkerNode()), nodes, onclose: vi.fn(), onremoved: vi.fn() };
    render(RemoveDialog, { props: p });
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    await vi.waitFor(() => expect(p.onremoved).toHaveBeenCalled());
    expect(asked?.force).toBe(false);
    expect(asked?.timeoutMs).toBeGreaterThan(REMOVE_TIMEOUT_MS - 1000);
  });

  it("removes it anyway, with force, once a Cluster folder's charge didn't move", async () => {
    const forced: boolean[] = [];
    const remove = (req: { force: boolean }) => {
      forced.push(req.force);
      if (!req.force) {
        throw new ConnectError("web didn't move", Code.Aborted, undefined, [{ desc: NotMovedSchema, value: {} }]);
      }
      return { confirmed: true };
    };
    const { nodes } = createClients(fixtureTransport(undefined, { nodes: { remove } }));
    const p = { node: checkedNode(offlineWorkerNode()), nodes, onclose: vi.fn(), onremoved: vi.fn() };
    render(RemoveDialog, { props: p });
    expect(screen.queryByRole("button", { name: "Remove anyway" })).toBeNull();
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    expect((await screen.findByRole("alert")).textContent).toBe("Not removed. (web didn't move)");
    await fireEvent.click(screen.getByRole("button", { name: "Remove anyway" }));
    await vi.waitFor(() => expect(p.onremoved).toHaveBeenCalled());
    expect(forced).toEqual([false, true]);
  });

  it("explains a refusal from the call's code table, with the server's message", async () => {
    const remove = () => {
      throw new ConnectError("the last leader-eligible node", Code.FailedPrecondition);
    };
    const { nodes } = createClients(fixtureTransport(undefined, { nodes: { remove } }));
    render(RemoveDialog, {
      props: { node: checkedNode(leaderNode()), nodes, onclose: vi.fn(), onremoved: vi.fn() },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Remove" }));
    expect((await screen.findByRole("alert")).textContent).toBe(
      "This is the last node that stores the CA, so it cannot be removed. (the last leader-eligible node)",
    );
  });
});
