import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { fireEvent, render, screen } from "@testing-library/svelte";
import { describe, expect, it } from "vitest";
import { createClients } from "../lib/api";
import { checkedNode } from "../lib/state.svelte";
import {
  eligibleNode,
  fixtureTransport,
  LEADER_VERSION,
  leaderNode,
  offlineWorkerNode,
  pendingNode,
  WORKER_LAST_HEARD,
} from "../testing/fixtures";
import NodeRow from "./NodeRow.svelte";

const { nodes } = createClients(fixtureTransport());

describe("NodeRow", () => {
  it("renders a node's name inside a <bdi>, as text", () => {
    const name = "abc‮def";
    const { container } = render(NodeRow, { props: { node: checkedNode({ ...leaderNode(), name }), history: [], nodes } });
    const bdis = [...container.querySelectorAll("bdi")];
    expect(bdis.map((b) => b.textContent)).toContain(name);
  });

  it("shows an unavailable GPU as a dash", () => {
    render(NodeRow, { props: { node: checkedNode(eligibleNode()), history: [], nodes } });
    expect(screen.getByText("GPU —")).toBeTruthy();
  });

  it("shows a measured GPU as a percent, with CPU, memory and disk", () => {
    render(NodeRow, { props: { node: checkedNode(leaderNode()), history: [], nodes } });
    expect(screen.getByText(/^GPU \d+%$/)).toBeTruthy();
    expect(screen.getByText(/^CPU \d+%$/)).toBeTruthy();
    expect(screen.getByText("MEM 6.1G/16G")).toBeTruthy();
    expect(screen.getByText("DISK 41%")).toBeTruthy();
  });

  it("names the role: leader, stores the CA for any other node that may lead, or worker", () => {
    const { unmount } = render(NodeRow, { props: { node: checkedNode(leaderNode()), history: [], nodes } });
    expect(screen.getByText("leader")).toBeTruthy();
    unmount();
    render(NodeRow, { props: { node: checkedNode(eligibleNode()), history: [], nodes } });
    expect(screen.getByText("stores the CA")).toBeTruthy();
  });

  it("shows the disk in words, with the reason it can't tell as its title", () => {
    const { unmount } = render(NodeRow, { props: { node: checkedNode(leaderNode()), history: [], nodes } });
    expect(screen.getByText("encrypted").getAttribute("title")).toBeNull();
    unmount();
    render(NodeRow, { props: { node: checkedNode(offlineWorkerNode()), history: [], nodes } });
    expect(screen.getByText("can't tell").getAttribute("title")).toBe("its Homestead doesn't report it");
  });

  it("has a Store CA checkbox, checked unless the node's priority is never", () => {
    const { unmount } = render(NodeRow, { props: { node: checkedNode(leaderNode()), history: [], nodes } });
    expect((screen.getByRole("checkbox", { name: "Store CA" }) as HTMLInputElement).checked).toBe(true);
    unmount();
    render(NodeRow, { props: { node: checkedNode(offlineWorkerNode()), history: [], nodes } });
    expect((screen.getByRole("checkbox", { name: "Store CA" }) as HTMLInputElement).checked).toBe(false);
  });

  it("flags a CA on an unencrypted disk, and only that", () => {
    const flag = "CA on an unencrypted disk";
    const { unmount } = render(NodeRow, { props: { node: checkedNode(eligibleNode()), history: [], nodes } });
    expect(screen.getByText(flag)).toBeTruthy();
    unmount();
    const encrypted = render(NodeRow, { props: { node: checkedNode(leaderNode()), history: [], nodes } });
    expect(screen.queryByText(flag)).toBeNull();
    encrypted.unmount();
    render(NodeRow, { props: { node: checkedNode(offlineWorkerNode()), history: [], nodes } });
    expect(screen.queryByText(flag)).toBeNull();
  });

  it("gives a node waiting for approval no checkbox", () => {
    render(NodeRow, { props: { node: checkedNode(pendingNode()), history: [], nodes } });
    expect(screen.queryByRole("checkbox")).toBeNull();
  });

  it("asks before it changes anything, and does not follow the node's link", async () => {
    location.hash = "#/nodes";
    render(NodeRow, { props: { node: checkedNode(offlineWorkerNode()), history: [], nodes } });
    const box = screen.getByRole("checkbox", { name: "Store CA" }) as HTMLInputElement;
    await fireEvent.click(box);
    expect(screen.getByRole("dialog", { name: "Store the CA on pi-attic?" })).toBeTruthy();
    expect(location.hash).toBe("#/nodes");
    expect(box.checked).toBe(false);
    location.hash = "";
  });

  it("shows the node's short version, with the whole as its title, or that it is unknown", () => {
    const { unmount } = render(NodeRow, { props: { node: checkedNode(leaderNode()), history: [], nodes } });
    expect(screen.getByText("1e615bf").getAttribute("title")).toBe(LEADER_VERSION);
    unmount();
    render(NodeRow, { props: { node: checkedNode(offlineWorkerNode()), history: [], nodes } });
    expect(screen.getByText("version unknown")).toBeTruthy();
  });

  it("shows an offline node's time last heard in place of its usage", () => {
    render(NodeRow, { props: { node: checkedNode(offlineWorkerNode()), history: [], nodes } });
    expect(screen.getByText("worker")).toBeTruthy();
    expect(screen.getByText("offline since 09:14")).toBeTruthy();
    expect(screen.queryByText(/^CPU/)).toBeNull();
  });

  it("says offline without a time when the answering node has not heard from it", () => {
    const node = checkedNode({ ...offlineWorkerNode(), lastHeard: undefined });
    render(NodeRow, { props: { node, history: [], nodes } });
    expect(screen.getByText("offline, not heard from since the node serving this page started")).toBeTruthy();
  });

  it("names the problem a node has", () => {
    render(NodeRow, { props: { node: checkedNode(eligibleNode()), history: [], nodes } });
    expect(screen.getByText("missing the data key")).toBeTruthy();
  });

  it("links to the node's page", () => {
    render(NodeRow, { props: { node: checkedNode(leaderNode()), history: [], nodes } });
    expect(screen.getByRole("link").getAttribute("href")).toBe(`#/nodes/${leaderNode().id}`);
  });

  it("keeps the date and time last heard in its title", () => {
    const node = checkedNode({ ...offlineWorkerNode(), lastHeard: timestampFromDate(WORKER_LAST_HEARD) });
    render(NodeRow, { props: { node, history: [], nodes } });
    expect(screen.getByText("offline since 09:14").getAttribute("title")).toBe("last heard 2026-12-04 09:14");
  });
});
