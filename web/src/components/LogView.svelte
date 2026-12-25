<!-- A container's logs, as WorkloadsService.Logs streams them: the last
     lines, then the new ones as they are printed, what Podman wrote apart
     from what the app did, and each mark as a divider. With more than one
     node, of the one picked, or of all of them, each line then with its
     node. It stays at the bottom until the user scrolls up, and again once
     they are back there. A stream that ends is opened again; its lines
     replace those shown. At the top, the older lines that are kept are
     called for, a page at a time: the newest make room for them, and are
     back once the user is at the bottom. -->
<script lang="ts">
  import type { Timestamp } from "@bufbuild/protobuf/wkt";
  import type { Client } from "@connectrpc/connect";
  import { tick } from "svelte";
  import type { WorkloadOnNode, WorkloadsService, WorkloadsServiceLogsResponse } from "../gen/homestead/v1/public_pb";
  import { LogMark, LogSource, type LogLine } from "../gen/homestead/v1/records_pb";
  import { contractError } from "../lib/api";
  import { clockSeconds, dateTime, logMarkName, unknownNode } from "../lib/format";
  import { errorText } from "../lib/outcomes";
  import { WatchLoop } from "../lib/watch";

  // The most lines held, marks included: the oldest go first.
  const MAX_LINES = 5000;
  // How near an end of the box counts as there, in pixels: scrollTop may be
  // a fraction.
  const AT_END_PX = 4;

  // nodes are the container's rows.
  let {
    name,
    nodes,
    workloads,
    onclose,
  }: {
    name: string;
    nodes: readonly WorkloadOnNode[];
    workloads: Client<typeof WorkloadsService>;
    onclose: () => void;
  } = $props();

  // A line as it is shown: node names its node, by the name it had as the
  // line came.
  interface ShownLine {
    key: number;
    line: LogLine;
    node: string;
  }

  // undefined until the stream's first message.
  let lines = $state.raw<readonly ShownLine[] | undefined>(undefined);
  let error = $state.raw<string | undefined>(undefined);
  let picked = $state("");
  // The node whose logs are shown; empty for all of them, as once the
  // container has left the one picked.
  const nodeId = $derived(nodes.some((n) => n.nodeId === picked) ? picked : "");
  // Kept lines may be from a node the container has left.
  const showNodes = $derived(
    nodeId === "" && (nodes.length > 1 || (lines?.some((l) => l.line.nodeId !== nodes[0]?.nodeId) ?? false)),
  );

  let nextKey = 0;
  function shown(line: LogLine): ShownLine {
    if (line.mark === LogMark.UNSPECIFIED && line.source === LogSource.UNSPECIFIED) {
      throw contractError(`Logs sent a line of ${name} with no source`);
    }
    const node = nodes.find((n) => n.nodeId === line.nodeId)?.nodeName ?? unknownNode(line.nodeId);
    return { key: nextKey++, line, node };
  }

  const request = $derived({ name, ...(nodeId === "" ? {} : { nodeId }) });
  // Whether older lines than those shown may be kept.
  let more = false;
  // Whether the newest lines have made room for older ones: the stream's no
  // longer go with those shown.
  let detached = false;
  // Counts the streams opened to be back at the newest lines.
  let restarts = $state(0);
  // The call for older lines, while there is one, and why the last failed.
  let older: AbortController | undefined;
  let olderError = $state.raw<string | undefined>(undefined);

  function endOlder(): void {
    older?.abort();
    older = undefined;
    olderError = undefined;
  }

  $effect(() => {
    void restarts;
    const following = { ...request, follow: true };
    const loop = new WatchLoop<WorkloadsServiceLogsResponse>("LogView", " of the logs", {
      open: (signal) => workloads.logs(following, { signal }),
      apply: (response, first, signal) => {
        if (signal.aborted) return; // another node was picked
        error = undefined;
        if (detached) return;
        if (first) {
          endOlder();
          more = response.more;
        }
        if (!first && response.lines.length === 0) return;
        const all = [...(first ? [] : (lines ?? [])), ...response.lines.map(shown)];
        if (all.length > MAX_LINES) more = true;
        lines = all.slice(-MAX_LINES);
      },
      closed: () => {},
      failed: (text) => (error = text),
    });
    loop.start();
    return () => {
      loop.stop();
      endOlder();
      lines = undefined;
      error = undefined;
      more = false;
      detached = false;
      atBottom = true;
    };
  });

  let box: HTMLElement;
  let atBottom = true;
  $effect(() => {
    if (lines !== undefined && atBottom) box.scrollTop = box.scrollHeight;
  });
  function onscroll(): void {
    atBottom = box.scrollHeight - box.scrollTop - box.clientHeight <= AT_END_PX;
    if (atBottom && detached) restarts++;
    else if (box.scrollTop <= AT_END_PX) void loadOlder();
  }

  function isOlder(a: Timestamp, b: Timestamp): boolean {
    return a.seconds < b.seconds || (a.seconds === b.seconds && a.nanos < b.nanos);
  }

  function oldestTime(): Timestamp | undefined {
    let oldest: Timestamp | undefined;
    for (const { line } of lines ?? []) {
      if (line.time && (!oldest || isOlder(line.time, oldest))) oldest = line.time;
    }
    return oldest;
  }

  // Puts the kept lines from before those shown above them, and leaves the
  // same lines in view.
  async function loadOlder(): Promise<void> {
    const before = oldestTime();
    if (!more || older || !before) return;
    olderError = undefined;
    const call = new AbortController();
    older = call;
    try {
      const page: LogLine[] = [];
      let pageMore = false;
      for await (const response of workloads.logs({ ...request, before }, { signal: call.signal })) {
        page.push(...response.lines);
        pageMore = response.more;
      }
      if (call.signal.aborted) return;
      const all = [...page.map(shown), ...(lines ?? [])];
      more = pageMore;
      const height = box.scrollHeight;
      const top = box.scrollTop;
      lines = all;
      await tick();
      box.scrollTop = top + box.scrollHeight - height;
      if (all.length > MAX_LINES) {
        detached = true;
        lines = all.slice(0, MAX_LINES);
      }
    } catch (err) {
      if (!call.signal.aborted) olderError = errorText(err);
    } finally {
      if (older === call) older = undefined;
    }
  }
</script>

<section aria-labelledby="logs-title">
  <div class="head">
    <h2 id="logs-title">Logs</h2>
    {#if nodes.length > 1}
      <select aria-label="Node" value={nodeId} onchange={(e) => (picked = e.currentTarget.value)}>
        <option value="">All nodes</option>
        {#each nodes as n (n.nodeId)}
          <option value={n.nodeId}>{n.nodeName}</option>
        {/each}
      </select>
    {/if}
    <button type="button" onclick={onclose}>Close</button>
  </div>
  {#if error}<p class="error" role="alert"><bdi>{error}</bdi></p>{/if}
  {#if olderError}<p class="error" role="alert"><bdi>{olderError}</bdi></p>{/if}
  <!-- Focusable, to scroll it with the keys. -->
  <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
  <div class="box" role="log" aria-label="Logs of {name}" aria-live="off" tabindex="0" bind:this={box} {onscroll}>
    {#if lines === undefined}
      <p class="hint">Loading…</p>
    {:else if lines.length === 0}
      <p class="hint">no lines yet</p>
    {:else}
      <ul>
        {#each lines as { key, line, node } (key)}
          {#if line.mark !== LogMark.UNSPECIFIED}
            <li class="mark">
              {#if showNodes}<bdi class="node">{node}</bdi>{/if}
              <span>{logMarkName(line.mark)}</span>
            </li>
          {:else}
            <li class:podman={line.source === LogSource.PODMAN}>
              {#if line.time}<time title={dateTime(line.time)}>{clockSeconds(line.time)}</time>{/if}
              {#if showNodes}<bdi class="node">{node}</bdi>{/if}
              <bdi class="text">{line.text}</bdi>
            </li>
          {/if}
        {/each}
      </ul>
    {/if}
  </div>
</section>

<style>
  section {
    margin-top: 1rem;
  }

  .head {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    margin-bottom: 0.25rem;
  }

  h2 {
    margin: 0 auto 0 0;
    font-size: 1rem;
  }

  .box {
    height: 24rem;
    overflow: auto;
    padding: 0.5rem 0.75rem;
    border: 1px solid var(--border);
    background: var(--surface);
    font-family: var(--mono);
    font-size: 0.8125rem;
  }

  ul {
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .text {
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }

  time,
  .node {
    color: var(--muted);
  }

  .podman {
    color: var(--muted);
    font-style: italic;
  }

  .mark {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    color: var(--warn-text);
  }

  .mark::before,
  .mark::after {
    content: "";
    flex: 1;
    border-top: 1px solid var(--border);
  }
</style>
