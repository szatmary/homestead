<!-- One container's page (spec §6.8, §5.10): its image, the image's
     platforms, and how many of its copies run, with why no more are placed
     while fewer are than it wants, and where a copy goes if its node goes down;
     Stop, Start and Restart; a row for each node it is assigned, with its state, how long it has been
     up, its restarts, links to open it, and Move for a copy that waits for
     its node; below the rows, that the image's platforms are being read, or
     why they could not be, if so; each Synced folder, with how each store
     node's copy of it stands; its logs, once Logs is pressed; and the editor
     of its definition, which the rest of the page keeps updating around. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { flushSync, onMount } from "svelte";
  import LogView from "../components/LogView.svelte";
  import MoveCopyDialog from "../components/MoveCopyDialog.svelte";
  import NoContainer from "../components/NoContainer.svelte";
  import RunButtons from "../components/RunButtons.svelte";
  import RemoveWorkloadDialog from "../components/RemoveWorkloadDialog.svelte";
  import WorkloadEditor from "../components/WorkloadEditor.svelte";
  import {
    SyncedState,
    type SecretsService,
    type WorkloadOnNode,
    type WorkloadsService,
  } from "../gen/homestead/v1/public_pb";
  import { WorkloadState } from "../gen/homestead/v1/records_pb";
  import { dateTime, platformText, secondsUntil, syncedStateName, upFor, workloadStateName } from "../lib/format";
  import type { ClusterStore } from "../lib/state.svelte";
  import { ifNodeGoesDown, runningWords, syncedFolders, waitsForItsNode, whyShort } from "../lib/workload";
  import type { HeldView, HeldWorkload } from "../lib/workloads.svelte";

  // view is undefined until the first view arrives. store names the nodes of
  // the container's node list, and gives those it may be limited to.
  let {
    view,
    workloads,
    secrets,
    store,
    name,
  }: {
    view: HeldView | undefined;
    workloads: Client<typeof WorkloadsService>;
    secrets: Client<typeof SecretsService>;
    store: ClusterStore;
    name: string;
  } = $props();

  const workload = $derived(view?.workloads.find((w) => w.name === name));
  // Where a copy goes if its node goes down; empty when the page says nothing
  // of it.
  const goesDown = $derived(workload === undefined ? "" : ifNodeGoesDown(workload));
  const synced = $derived(workload === undefined ? [] : syncedFolders(workload));

  // The clock that "Up for" and "trying again" count against.
  let now = $state.raw(new Date());
  onMount(() => {
    const tick = setInterval(() => (now = new Date()), 1000);
    return () => clearInterval(tick);
  });

  let showLogs = $state(false);
  // The container as it was when the user opened the dialog, which the
  // dialog keeps until it closes, even once Watch shows the container gone.
  let removing = $state.raw<HeldWorkload | null>(null);
  // The row of the copy to move, as it was when the user opened the dialog.
  let moving = $state.raw<WorkloadOnNode | null>(null);
  // The user removed the container here: the editor goes before the page
  // does, so that leaving asks nothing of its unsaved changes.
  let removed = $state(false);
</script>

<p class="back"><a href="#/workloads">← All containers</a></p>

{#if view === undefined || workload === undefined}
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
      <RunButtons {name} stopped={workload.stopped} {workloads} />
      <button type="button" aria-expanded={showLogs} onclick={() => (showLogs = !showLogs)}>Logs</button>
      <button type="button" class="danger" onclick={() => (removing = workload)}>Remove…</button>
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

  {#if synced.length > 0}
    <section class="synced" aria-labelledby="synced-title">
      <h2 id="synced-title">Synced</h2>
      <div class="folders">
        {#each synced as s (s.folder)}
          <code><bdi>{s.folder}</bdi></code>
          <ul aria-label="{s.folder} on each node">
            {#each s.copies as c (c.nodeId)}
              <li class:warn={c.state !== SyncedState.IN_SYNC}><bdi>{c.nodeName}</bdi> {syncedStateName(c.state)}</li>
            {/each}
          </ul>
        {/each}
      </div>
    </section>
  {/if}

  {#if showLogs}<LogView {name} nodes={workload.nodes} {workloads} onclose={() => (showLogs = false)} />{/if}

  {#if !removed}<WorkloadEditor {workloads} {secrets} approved={store.approved} shares={view.shares} {workload} />{/if}
{/if}

{#if moving}
  <MoveCopyDialog {name} on={moving} {workloads} onclose={() => (moving = null)} />
{/if}

{#if removing}
  <RemoveWorkloadDialog
    workload={removing}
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
    flex-wrap: wrap;
    align-content: flex-start;
    justify-content: flex-end;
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

  .synced {
    margin-top: 1rem;
  }

  .synced h2 {
    margin: 0 0 0.25rem;
    font-size: 1rem;
  }

  .folders {
    display: grid;
    grid-template-columns: max-content 1fr;
    align-items: baseline;
    gap: 0.5rem 1rem;
  }

  .folders code {
    font-family: var(--mono);
  }

  .folders ul {
    display: flex;
    flex-wrap: wrap;
    gap: 0.25rem 1rem;
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .warn {
    color: var(--warn-text);
  }
</style>
