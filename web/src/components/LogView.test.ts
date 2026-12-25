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

// A line the app printed sec seconds into a minute.
function at(sec: number, text: string, nodeId = A.nodeId): Line {
  return { ...app(text, nodeId), time: timestampFromDate(new Date(2026, 11, 4, 9, 5, sec)) };
}

// A message of a call's first lines, with older ones kept.
function withMore(...lines: Line[]): WorkloadsServiceLogsResponse {
  return create(WorkloadsServiceLogsResponseSchema, { lines, more: true });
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

  // The log, as a box of 200 px with lines of 100 px each.
  function layOut(): HTMLElement {
    const log = screen.getByRole("log");
    Object.defineProperty(log, "scrollHeight", { get: () => 100 * within(log).queryAllByRole("listitem").length });
    Object.defineProperty(log, "clientHeight", { value: 200 });
    return log;
  }

  async function scrollTo(log: HTMLElement, top: number): Promise<void> {
    log.scrollTop = top;
    await fireEvent.scroll(log);
  }

  it("loads older lines at the top", async () => {
    const { requests, call } = renderLogs();
    const log = layOut();
    const live = await call(0);
    live.push(withMore({ source: LogSource.PODMAN, text: "pulled", nodeId: A.nodeId }, at(8, "eight"), at(7, "seven"), at(9, "nine")));
    await screen.findByText("nine");
    await scrollTo(log, 100);
    expect(requests).toHaveLength(1);
    await scrollTo(log, 0);
    const older = await call(1);
    expect(requests[1]).toMatchObject({ name: "app1", follow: false, before: at(7, "").time });
    expect(requests[1]?.nodeId).toBeUndefined();
    await scrollTo(log, 0); // one call at a time
    older.push(withMore(at(3, "three")));
    older.push(withMore(at(4, "four")));
    older.end();
    await screen.findByText("four");
    expect(requests).toHaveLength(2);
    expect(rows().map((r) => r?.replace(/^.*:\d\d /, "").trim())).toEqual(["three", "four", "pulled", "eight", "seven", "nine"]);
    expect(log.scrollTop).toBe(200); // the same lines are in view

    // New lines come below; and what comes says nothing of older ones.
    live.push(message(at(10, "ten")));
    await screen.findByText("ten");
    await scrollTo(log, 0);
    const last = await call(2);
    expect(requests[2]?.before).toEqual(at(3, "").time);
    last.push(message(at(1, "one")));
    last.end();
    await screen.findByText("one");
    await scrollTo(log, 0);
    expect(requests).toHaveLength(3); // no more are kept
  });

  it("asks for no older lines where none are kept", async () => {
    const { requests, call } = renderLogs();
    const log = layOut();
    (await call(0)).push(message(at(1, "one"), at(2, "two"), at(3, "three")));
    await screen.findByText("three");
    await scrollTo(log, 0);
    expect(requests).toHaveLength(1);
  });

  it("says why older lines don't come, and asks again", async () => {
    const { call } = renderLogs();
    const log = layOut();
    (await call(0)).push(withMore(at(1, "one"), at(2, "two"), at(3, "three")));
    await screen.findByText("three");
    await scrollTo(log, 0);
    (await call(1)).fail(new ConnectError("the kept logs can't be reached now", Code.Unavailable));
    expect((await screen.findByRole("alert")).textContent).toContain("the kept logs can't be reached now");
    await scrollTo(log, 0);
    const again = await call(2);
    again.push(message(at(0, "zero")));
    again.end();
    await screen.findByText("zero");
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("names the node of kept lines from one it has left", async () => {
    const { call } = renderLogs();
    (await call(0)).push(message(at(1, "before", B.nodeId), at(2, "after")));
    expect((await screen.findByText("after")).closest("li")?.textContent).toContain(A.nodeName);
    expect(screen.getByText("before").closest("li")?.querySelector(".node")?.textContent).toBeTruthy();
  });

  // The newest lines make room for older ones, and the stream is opened
  // again for them.
  it("goes back to the newest lines at the bottom", async () => {
    const { requests, call } = renderLogs();
    const log = layOut();
    const live = await call(0);
    const lines = (from: number, n: number): Line[] => Array.from({ length: n }, (_, i) => ({ ...at(9, `line ${from + i}`) }));
    live.push(withMore(...lines(1000, 4999), at(9, "newest")));
    await screen.findByText("newest", undefined, { timeout: 20_000 });
    await scrollTo(log, 0);
    const older = await call(1);
    older.push(withMore(...lines(0, 500)));
    older.end();
    await screen.findByText("line 0", undefined, { timeout: 20_000 });
    expect(rows()).toHaveLength(5000);
    expect(screen.queryByText("newest")).toBeNull();
    expect(log.scrollTop).toBe(50_000); // the same lines are in view
    live.push(message(at(10, "not next to the rest")));
    await scrollTo(log, 1000);
    expect(requests).toHaveLength(2);
    await scrollTo(log, log.scrollHeight - 200);
    (await call(2)).push(message(at(11, "now")));
    await screen.findByText("now", undefined, { timeout: 20_000 });
    expect(live.aborted).toBe(true);
    expect(rows()).toHaveLength(1);
  }, 60_000);
});
