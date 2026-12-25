<!-- A container's logs, as WorkloadsService.Logs streams them: the last
     lines, then the new ones as they are printed, what Podman wrote apart
     from what the app did, and each mark as a divider. With more than one
     node, of the one picked, or of all of them, each line then with its
     node. It stays at the bottom until the user scrolls up, and again once
     they are back there. A stream that ends is opened again; its lines
     replace those shown. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { WorkloadOnNode, WorkloadsService, WorkloadsServiceLogsResponse } from "../gen/homestead/v1/public_pb";
  import { LogMark, LogSource, type LogLine } from "../gen/homestead/v1/records_pb";
  import { contractError } from "../lib/api";
  import { clockSeconds, dateTime, logMarkName, unknownNode } from "../lib/format";
  import { WatchLoop } from "../lib/watch";

  // The most lines held, marks included: the oldest go first.
  const MAX_LINES = 5000;
  // How near the bottom counts as there, in pixels: scrollTop may be a
  // fraction.
  const AT_BOTTOM_PX = 4;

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
  const showNodes = $derived(nodeId === "" && nodes.length > 1);

  let nextKey = 0;
  function shown(line: LogLine): ShownLine {
    if (line.mark === LogMark.UNSPECIFIED && line.source === LogSource.UNSPECIFIED) {
      throw contractError(`Logs sent a line of ${name} with no source`);
    }
    const node = nodes.find((n) => n.nodeId === line.nodeId)?.nodeName ?? unknownNode(line.nodeId);
    return { key: nextKey++, line, node };
  }

  $effect(() => {
    const request = { name, follow: true, ...(nodeId === "" ? {} : { nodeId }) };
    const loop = new WatchLoop<WorkloadsServiceLogsResponse>("LogView", " of the logs", {
      open: (signal) => workloads.logs(request, { signal }),
      apply: (response, first, signal) => {
        if (signal.aborted) return; // another node was picked
        const held = first || lines === undefined ? [] : lines;
        if (first || response.lines.length > 0) lines = [...held, ...response.lines.map(shown)].slice(-MAX_LINES);
        error = undefined;
      },
      closed: () => {},
      failed: (text) => (error = text),
    });
    loop.start();
    return () => {
      loop.stop();
      lines = undefined;
      error = undefined;
      following = true;
    };
  });

  let box: HTMLElement;
  let following = true;
  $effect(() => {
    if (lines !== undefined && following) box.scrollTop = box.scrollHeight;
  });
  function onscroll(): void {
    following = box.scrollHeight - box.scrollTop - box.clientHeight <= AT_BOTTOM_PX;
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
