import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { render, screen } from "@testing-library/svelte";
import { describe, expect, it } from "vitest";
import { checkedNode } from "../lib/state.svelte";
import { eligibleNode, LEADER_VERSION, leaderNode, offlineWorkerNode, WORKER_LAST_HEARD } from "../testing/fixtures";
import NodeRow from "./NodeRow.svelte";

describe("NodeRow", () => {
  it("renders a node's name inside a <bdi>, as text", () => {
    const name = "abc‮def";
    const { container } = render(NodeRow, { props: { node: checkedNode({ ...leaderNode(), name }), history: [] } });
    const bdis = [...container.querySelectorAll("bdi")];
    expect(bdis.map((b) => b.textContent)).toContain(name);
  });

  it("shows an unavailable GPU as a dash", () => {
    render(NodeRow, { props: { node: checkedNode(eligibleNode()), history: [] } });
    expect(screen.getByText("GPU —")).toBeTruthy();
  });

  it("shows a measured GPU as a percent, with CPU, memory and disk", () => {
    render(NodeRow, { props: { node: checkedNode(leaderNode()), history: [] } });
    expect(screen.getByText(/^GPU \d+%$/)).toBeTruthy();
    expect(screen.getByText(/^CPU \d+%$/)).toBeTruthy();
    expect(screen.getByText("MEM 6.1G/16G")).toBeTruthy();
    expect(screen.getByText("DISK 41%")).toBeTruthy();
  });

  it("names the role, as homestead nodes does: leader, or ranked for a ranked node that may not lead now", () => {
    const { unmount } = render(NodeRow, { props: { node: checkedNode(leaderNode()), history: [] } });
    expect(screen.getByText("leader")).toBeTruthy();
    unmount();
    render(NodeRow, { props: { node: checkedNode(eligibleNode()), history: [] } });
    expect(screen.getByText("ranked")).toBeTruthy();
  });

  it("shows the node's short version, with the whole as its title, or that it is unknown", () => {
    const { unmount } = render(NodeRow, { props: { node: checkedNode(leaderNode()), history: [] } });
    expect(screen.getByText("1e615bf").getAttribute("title")).toBe(LEADER_VERSION);
    unmount();
    render(NodeRow, { props: { node: checkedNode(offlineWorkerNode()), history: [] } });
    expect(screen.getByText("version unknown")).toBeTruthy();
  });

  it("shows an offline node's time last heard in place of its usage", () => {
    render(NodeRow, { props: { node: checkedNode(offlineWorkerNode()), history: [] } });
    expect(screen.getByText("worker")).toBeTruthy();
    expect(screen.getByText("offline since 09:14")).toBeTruthy();
    expect(screen.queryByText(/^CPU/)).toBeNull();
  });

  it("says offline without a time when the answering node has not heard from it", () => {
    const node = checkedNode({ ...offlineWorkerNode(), lastHeard: undefined });
    render(NodeRow, { props: { node, history: [] } });
    expect(screen.getByText("offline, not heard from since the node serving this page started")).toBeTruthy();
  });

  it("names the problem a node has", () => {
    render(NodeRow, { props: { node: checkedNode(eligibleNode()), history: [] } });
    expect(screen.getByText("missing the data key")).toBeTruthy();
  });

  it("links to the node's page", () => {
    render(NodeRow, { props: { node: checkedNode(leaderNode()), history: [] } });
    expect(screen.getByRole("link").getAttribute("href")).toBe(`#/nodes/${leaderNode().id}`);
  });

  it("keeps the date and time last heard in its title", () => {
    const node = checkedNode({ ...offlineWorkerNode(), lastHeard: timestampFromDate(WORKER_LAST_HEARD) });
    render(NodeRow, { props: { node, history: [] } });
    expect(screen.getByText("offline since 09:14").getAttribute("title")).toBe("last heard 2026-12-04 09:14");
  });
});
