<!-- One container's page (spec §6.8, §5.10): its image, the image's
     platforms, and how many of its copies run, with why no more are placed
     while fewer are than it wants, and where a copy goes if its node goes down; a
     row for each node it is assigned, with its state, how long it has been
     up, its restarts, links to open it, and Move for a copy that waits for
     its node; below the rows, that the image's platforms are being read, or
     why they could not be, if so; and the editor of its definition, which
     the rest of the page keeps updating around. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { flushSync, onMount } from "svelte";
  import MoveCopyDialog from "../components/MoveCopyDialog.svelte";
  import NoContainer from "../components/NoContainer.svelte";
  import RemoveWorkloadDialog from "../components/RemoveWorkloadDialog.svelte";
  import WorkloadEditor from "../components/WorkloadEditor.svelte";
  import type { WorkloadOnNode, WorkloadsService } from "../gen/homestead/v1/public_pb";
  import { WorkloadState } from "../gen/homestead/v1/records_pb";
  import { dateTime, platformText, secondsUntil, upFor, workloadStateName } from "../lib/format";
  import type { ClusterStore } from "../lib/state.svelte";
  import { ifNodeGoesDown, listedNames, runningWords, waitsForItsNode, whyShort } from "../lib/workload";
  import type { HeldView, HeldWorkload } from "../lib/workloads.svelte";

  // view is undefined until the first view arrives. store names the nodes of
  // the container's node list, and gives those it may be limited to.
  let {
    view,
    workloads,
    store,
    name,
  }: {
    view: HeldView | undefined;
    workloads: Client<typeof WorkloadsService>;
    store: ClusterStore;
    name: string;
  } = $props();

  const workload = $derived(view?.workloads.find((w) => w.name === name));
  // The name of the node that keeps the container's paired storage; undefined
  // for a container with none.
  const storageNode = $derived(
    workload === undefined || workload.fields.pairedPaths.length === 0
      ? undefined
      : listedNames([workload.fields.pairedNode], store.approved, workload.removedNodes)[0],
  );

  // Where a copy goes if its node goes down; empty when the page says nothing
  // of it.
  const goesDown = $derived(workload === undefined ? "" : ifNodeGoesDown(workload));

  // The clock that "Up for" and "trying again" count against.
  let now = $state.raw(new Date());
  onMount(() => {
    const tick = setInterval(() => (now = new Date()), 1000);
    return () => clearInterval(tick);
  });

  // The container as it was when the user opened the dialog, and the name of
  // its storage node; the dialog keeps them until it closes, even once Watch
  // shows the container gone.
  let removing = $state.raw<{ workload: HeldWorkload; storageNode: string | undefined } | null>(null);
  // The row of the copy to move, as it was when the user opened the dialog.
  let moving = $state.raw<WorkloadOnNode | null>(null);
  // The user removed the container here: the editor goes before the page
  // does, so that leaving asks nothing of its unsaved changes.
  let removed = $state(false);
</script>

<p class="back"><a href="#/workloads">← All containers</a></p>

{#if workload === undefined}
  <NoContainer loading={view === undefined} {name} />
{:else}
  {@const fields = workload.fields}
  <div class="head">
    <div>
      <h1><bdi>{workload.name}</bdi></h1>
      <p class="image"><bdi>{fields.image}</bdi></p>
      {#if workload.platformsRead}
        <p class="image platforms">
          Platforms
          <!-- Unkeyed: an image may list one platform twice. -->
          {#each workload.platforms as p}
            <span class="tag">{platformText(p)}</span>
          {/each}
        </p>
      {/if}
      <p>
        {runningWords(workload)}{#each whyShort(workload) as why, i (why.reason)}<span class="why"
            >{i === 0 ? " · " : "; "}{why.reason} (<bdi>{why.nodes.join(", ")}</bdi>)</span
          >{/each}
      </p>
      {#if goesDown !== ""}<p class="hint">{goesDown}</p>{/if}
    </div>
    <div class="buttons">
      <button type="button" class="danger" onclick={() => (removing = { workload, storageNode })}>Remove…</button>
    </div>
  </div>

  <table>
    <thead>
      <tr><th>Node</th><th>State</th><th>Up for</th><th>Restarts</th><th>Open</th></tr>
    </thead>
    <tbody>
      {#each workload.nodes as on (on.nodeId)}
        <tr>
          <td class="node"><bdi>{on.nodeName}</bdi></td>
          <td>
            {#if on.state === WorkloadState.BLOCKED}
              <a href="#/doctor">{workloadStateName(on.state)}</a>
            {:else}
              {workloadStateName(on.state)}
            {/if}
            {#if on.detail}<span class="detail"><bdi>{on.detail}</bdi></span>{/if}
            {#if on.state === WorkloadState.FAILED && on.nextStart}
              <span class="detail">trying again in {secondsUntil(on.nextStart, now)} s</span>
            {/if}
            {#if waitsForItsNode(fields, on)}
              <button type="button" class="move" onclick={() => (moving = on)}>Move to another node…</button>
            {/if}
          </td>
          <td>{#if on.state === WorkloadState.RUNNING && on.runningSince}{upFor(on.runningSince, now)}{/if}</td>
          <td>{#if on.state !== WorkloadState.OFFLINE && on.state !== WorkloadState.NO_REPORT}{on.restarts}{/if}</td>
          <td>
            {#if on.state === WorkloadState.RUNNING}
              {#each workload.openPorts as port (port)}
                <a href="http://{on.hostname}.local:{port}/" target="_blank" rel="noopener">:{port}</a>
              {/each}
            {/if}
          </td>
        </tr>
      {/each}
    </tbody>
  </table>

  {#if workload.platformsError}
    <p class="error"><bdi>{workload.platformsError}</bdi></p>
    <p class="hint">
      {#if workload.platformsRead}
        Placed by the image's platforms as read {dateTime(workload.platformsRead)}.
      {:else}
        The image's platforms have never been read, so it runs on no node until a read works.
      {/if}
    </p>
  {:else if workload.platformsRead === undefined}
    <p class="hint">reading the image's platforms</p>
  {/if}

  {#if !removed}<WorkloadEditor {workloads} approved={store.approved} {workload} />{/if}
{/if}

{#if moving}
  <MoveCopyDialog {name} on={moving} {workloads} onclose={() => (moving = null)} />
{/if}

{#if removing}
  <RemoveWorkloadDialog
    workload={removing.workload}
    storageNode={removing.storageNode}
    {workloads}
    onclose={() => (removing = null)}
    onremoved={() => {
      removed = true;
      flushSync();
      location.hash = "#/workloads";
    }}
  />
{/if}

<style>
  .back {
    margin: 0 0 0.5rem;
  }

  .head {
    display: flex;
    justify-content: space-between;
    gap: 1rem;
  }

  h1 {
    margin: 0;
  }

  .head p {
    margin: 0.125rem 0;
  }

  .image {
    color: var(--muted);
  }

  .buttons {
    display: flex;
    align-items: flex-start;
    gap: 0.5rem;
  }

  table {
    width: 100%;
    margin-top: 1rem;
    border-collapse: collapse;
    background: var(--surface);
    border: 1px solid var(--border);
  }

  th,
  td {
    padding: 0.5rem 0.75rem;
    text-align: left;
    vertical-align: top;
    border-top: 1px solid var(--border);
  }

  th {
    border-top: none;
    font-size: 0.875rem;
    color: var(--muted);
  }

  td {
    font-variant-numeric: tabular-nums;
  }

  .why {
    color: var(--warn-text);
  }

  .detail {
    display: block;
    white-space: pre-line;
    color: var(--warn-text);
    font-size: 0.875rem;
  }

  .move {
    margin-top: 0.25rem;
    font-size: 0.875rem;
  }

  .platforms {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    gap: 0.25rem;
  }

  .tag {
    padding: 0 0.4rem;
    border: 1px solid var(--border);
    border-radius: var(--radius);
    color: var(--muted);
    font-family: var(--mono);
    font-size: 0.8125rem;
  }

  .node {
    white-space: nowrap;
  }
</style>
