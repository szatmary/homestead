import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  WorkloadsServiceLogsResponseSchema,
  type WorkloadsServiceLogsRequest,
  type WorkloadsServiceLogsResponse,
} from "../gen/homestead/v1/public_pb";
import { LogMark, LogSource, WorkloadState, type LogLineSchema } from "../gen/homestead/v1/records_pb";
import { createClients } from "../lib/api";
import { RECONNECT_DELAY_MS } from "../lib/watch";
import { Feed } from "../testing/feed";
import { fixtureTransport } from "../testing/fixtures";
import { onNode } from "../testing/workloads";
import LogView from "./LogView.svelte";

type Line = MessageInitShape<typeof LogLineSchema>;

const A = onNode(1, WorkloadState.RUNNING);
const B = onNode(2, WorkloadState.RUNNING);

function app(text: string, nodeId = A.nodeId): Line {
  return { source: LogSource.APP, time: timestampFromDate(new Date(2026, 11, 4, 9, 5, 7)), text, nodeId };
}

function mark(m: LogMark, nodeId = A.nodeId): Line {
  return { mark: m, nodeId };
}

function message(...lines: Line[]): WorkloadsServiceLogsResponse {
  return create(WorkloadsServiceLogsResponseSchema, { lines });
}

// Shows the logs of app1 on nodes. Each call of Logs gets a feed of its own.
function renderLogs(nodes = [A]) {
  const feeds: Feed<WorkloadsServiceLogsResponse>[] = [];
  const requests: WorkloadsServiceLogsRequest[] = [];
  const { workloads } = createClients(
    fixtureTransport(undefined, {
      workloads: {
        logs: (req, ctx) => {
          const feed = new Feed<WorkloadsServiceLogsResponse>();
          feeds.push(feed);
          requests.push(req);
          return feed.serve(ctx.signal);
        },
      },
    }),
  );
  const onclose = vi.fn();
  const view = render(LogView, { props: { name: "app1", nodes, workloads, onclose } });
  const call = async (i: number): Promise<Feed<WorkloadsServiceLogsResponse>> => {
    await waitFor(() => expect(feeds.length).toBeGreaterThan(i));
    return feeds[i]!;
  };
  return { view, requests, onclose, call };
}

function rows(): (string | null)[] {
  return within(screen.getByRole("log")).getAllByRole("listitem").map((r) => r.textContent);
}

afterEach(() => vi.useRealTimers());

describe("LogView", () => {
  it("shows lines and dividers", async () => {
    const { requests, call } = renderLogs();
    const feed = await call(0);
    expect(requests[0]).toMatchObject({ name: "app1", tail: 0, follow: true });
    expect(requests[0]?.nodeId).toBeUndefined();
    feed.push(
      message(
        { source: LogSource.PODMAN, text: "pulled", nodeId: A.nodeId },
        app("hello <b>"),
        mark(LogMark.RESTARTED),
        mark(LogMark.SKIPPED),
        mark(LogMark.SECRETS_UNKNOWN),
      ),
    );
    const hello = (await screen.findByText("hello <b>")).closest("li");
    expect(hello?.textContent).toContain("09:05:07");
    expect(hello?.classList.contains("podman")).toBe(false);
    expect(screen.getByText("pulled").closest("li")?.classList.contains("podman")).toBe(true);
    for (const words of ["restarted", "lines skipped", "secrets unknown"]) {
      expect(screen.getByText(words).closest("li")?.classList.contains("mark")).toBe(true);
    }
    expect(screen.queryByRole("combobox")).toBeNull();
    expect(screen.queryByText(A.nodeName)).toBeNull();
  });

  it("shows node offline", async () => {
    const { call } = renderLogs([A, B]);
    (await call(0)).push(message(app("hello"), mark(LogMark.NODE_OFFLINE, B.nodeId)));
    const divider = (await screen.findByText("node offline")).closest("li");
    expect(divider?.textContent).toContain(B.nodeName);
    expect(screen.getByText("hello").closest("li")?.textContent).toContain(A.nodeName);
  });

  it("keeps 5000 lines", async () => {
    const { call } = renderLogs();
    const feed = await call(0);
    for (let from = 0; from < 6000; from += 500) {
      feed.push(message(...Array.from({ length: 500 }, (_, i) => app(`line ${from + i}`))));
    }
    await screen.findByText("line 5999", undefined, { timeout: 20_000 });
    const shown = rows();
    expect(shown).toHaveLength(5000);
    expect(shown[0]).toContain("line 1000");
  }, 60_000);

  it("says when there are no lines", async () => {
    const { call } = renderLogs();
    expect(screen.getByText("Loading…")).toBeTruthy();
    (await call(0)).push(message());
    expect(await screen.findByText("no lines yet")).toBeTruthy();
  });

  it("aborts the call when closed", async () => {
    const { view, onclose, call } = renderLogs();
    const feed = await call(0);
    await fireEvent.click(screen.getByRole("button", { name: "Close" }));
    expect(onclose).toHaveBeenCalledOnce();
    view.unmount();
    await waitFor(() => expect(feed.aborted).toBe(true));
  });

  it("calls again for the node picked, and for all of them", async () => {
    const { requests, call } = renderLogs([A, B]);
    const all = await call(0);
    all.push(message(app("from both")));
    await screen.findByText("from both");
    const picker = screen.getByRole("combobox", { name: "Node" });
    expect(within(picker).getAllByRole("option").map((o) => o.textContent)).toEqual(["All nodes", A.nodeName, B.nodeName]);
    await fireEvent.change(picker, { target: { value: B.nodeId } });
    const one = await call(1);
    expect(all.aborted).toBe(true);
    expect(requests[1]?.nodeId).toBe(B.nodeId);
    expect(screen.queryByText("from both")).toBeNull();
    one.push(message(app("from b", B.nodeId)));
    expect((await screen.findByText("from b")).closest("li")?.textContent).not.toContain(B.nodeName);
    await fireEvent.change(picker, { target: { value: "" } });
    await call(2);
    expect(requests[2]?.nodeId).toBeUndefined();
  });

  it("keeps the lines of a broken stream until the next one's replace them", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { call } = renderLogs();
    const first = await call(0);
    first.push(message(app("old")));
    await screen.findByText("old");
    first.fail(new ConnectError("the node stopped", Code.Unavailable));
    expect(await screen.findByRole("alert")).toBeTruthy();
    expect(screen.getByText("old")).toBeTruthy();
    await vi.advanceTimersByTimeAsync(RECONNECT_DELAY_MS);
    (await call(1)).push(message(app("new")));
    await screen.findByText("new");
    expect(rows()).toHaveLength(1);
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("follows the bottom until the user scrolls up", async () => {
    const { call } = renderLogs();
    const feed = await call(0);
    const log = screen.getByRole("log");
    // jsdom lays nothing out: 1000 px of lines in a box of 200.
    Object.defineProperty(log, "scrollHeight", { value: 1000 });
    Object.defineProperty(log, "clientHeight", { value: 200 });
    feed.push(message(app("one")));
    await screen.findByText("one");
    expect(log.scrollTop).toBe(1000);
    log.scrollTop = 300;
    await fireEvent.scroll(log);
    feed.push(message(app("two")));
    await screen.findByText("two");
    expect(log.scrollTop).toBe(300);
    log.scrollTop = 800;
    await fireEvent.scroll(log);
    feed.push(message(app("three")));
    await screen.findByText("three");
    expect(log.scrollTop).toBe(1000);
  });
});
