<!-- One container's page (spec §6.8, §5.10): its image, the image's
     platforms, and how many of its copies run; a row for each node it is
     assigned, with its state, how long it has been up, its restarts, links to
     open it, and Move for a copy that waits for its node; below the rows,
     each node it does not run on, with the leader's reason, or that the
     image's platforms are being read; why the platforms could not be read, if
     so; and its definition on read-only Form and File tabs. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { onMount } from "svelte";
  import DefinitionTabs from "../components/DefinitionTabs.svelte";
  import MoveCopyDialog from "../components/MoveCopyDialog.svelte";
  import NoContainer from "../components/NoContainer.svelte";
  import RemoveWorkloadDialog from "../components/RemoveWorkloadDialog.svelte";
  import type { WorkloadOnNode, WorkloadsService } from "../gen/homestead/v1/public_pb";
  import { WorkloadState } from "../gen/homestead/v1/records_pb";
  import { ANY_NODE, EVERY_NODE, FIELD, type Tab } from "../lib/definition";
  import { dateTime, failoverName, platformText, secondsUntil, upFor, workloadStateName } from "../lib/format";
  import { workloadEditHref } from "../lib/route";
  import type { ClusterStore } from "../lib/state.svelte";
  import { listedNames, runningWords, waitsForItsNode } from "../lib/workload";
  import type { HeldView, HeldWorkload } from "../lib/workloads.svelte";

  // view is undefined until the first view arrives. store names the nodes of
  // the container's node list.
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

  // The clock that "Up for" and "trying again" count against.
  let now = $state.raw(new Date());
  onMount(() => {
    const tick = setInterval(() => (now = new Date()), 1000);
    return () => clearInterval(tick);
  });

  let tab = $state<Tab>("form");

  // The container as it was when the user opened the dialog, and the name of
  // its storage node; the dialog keeps them until it closes, even once Watch
  // shows the container gone.
  let removing = $state.raw<{ workload: HeldWorkload; storageNode: string | undefined } | null>(null);
  // The row of the copy to move, as it was when the user opened the dialog.
  let moving = $state.raw<WorkloadOnNode | null>(null);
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
      <p>{runningWords(workload)}</p>
    </div>
    <div class="buttons">
      <a class="button" href={workloadEditHref(workload.name)}>Edit</a>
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
  {#if workload.unplaced.length > 0 || workload.removedNodes.length > 0}
    <h2 class="minor">Not running on</h2>
    <dl class="unplaced">
      {#each workload.unplaced as u (u.nodeId)}
        <dt><bdi>{u.nodeName}</bdi></dt>
        <dd><bdi>{u.reason}</bdi></dd>
      {/each}
      {#if workload.removedNodes.length > 0}
        <dd class="removed">a node in this container's list was removed</dd>
      {/if}
    </dl>
  {/if}

  <section class="page-section">
    <h2>Definition</h2>
    <DefinitionTabs selected={tab} onselect={(t) => (tab = t)}>
      {#if tab === "form"}
        <dl>
          <dt>{FIELD.image}</dt>
          <dd><bdi>{fields.image}</bdi></dd>
          <dt>{FIELD.command}</dt>
          <dd>{#if fields.command}<code><bdi>{fields.command}</bdi></code>{:else}the image's own{/if}</dd>
          <dt>{FIELD.ports}</dt>
          <dd>
            <!-- Unkeyed: a file may publish one host port twice, which Podman
                 then refuses, and this page is where the user looks. -->
            {#each fields.ports as p}
              <div>{p.host} → {p.container}/{p.protocol}</div>
            {:else}
              none
            {/each}
          </dd>
          <dt>{FIELD.environment}</dt>
          <dd>
            <!-- Unkeyed: a file may set one variable twice; the last wins. -->
            {#each fields.environment as e}
              <div><code><bdi>{e.key}={e.value}</bdi></code></div>
            {:else}
              none
            {/each}
          </dd>
          <dt>{FIELD.copies}</dt>
          <dd>{fields.allNodes ? EVERY_NODE : fields.copies}</dd>
          <dt>{FIELD.nodes}</dt>
          <dd>
            <!-- Unkeyed: two nodes may share a name. -->
            {#each listedNames(fields.nodes, store.approved, workload.removedNodes) as listed}
              <div><bdi>{listed}</bdi></div>
            {:else}
              {ANY_NODE}
            {/each}
          </dd>
          {#if !fields.allNodes}
            <dt>{FIELD.failover}</dt>
            <dd>{failoverName(fields.failover)}</dd>
          {/if}
          {#if storageNode !== undefined}
            <dt>{FIELD.storage}</dt>
            <dd><div><bdi>{fields.pairedPaths.join(", ")}</bdi> on <bdi>{storageNode}</bdi></div></dd>
          {/if}
        </dl>
        {#if workload.fileOnly.length > 0}
          <h3>Settings only in the file</h3>
          <ul class="file-only">
            {#each workload.fileOnly as s (s.line)}
              <li><span class="hint">[{s.section}], line {s.line}:</span> <code><bdi>{s.key}={s.value}</bdi></code></li>
            {/each}
          </ul>
        {/if}
      {:else}
        <pre><bdi>{workload.file}</bdi></pre>
      {/if}
    </DefinitionTabs>
  </section>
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

  /* A heading under the rows, as small as the rows' own. */
  .minor {
    margin: 1rem 0 0.25rem;
    font-size: 0.875rem;
    color: var(--muted);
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

  /* A node's name in "Not running on" is the row's label, not a muted term. */
  .unplaced dt {
    color: inherit;
  }

  .node {
    white-space: nowrap;
  }

  .removed {
    grid-column: 1 / -1;
  }

  dl {
    display: grid;
    grid-template-columns: max-content 1fr;
    gap: 0.25rem 1.5rem;
    margin: 0;
  }

  dt {
    color: var(--muted);
  }

  dd {
    margin: 0;
    overflow-wrap: anywhere;
  }

  h3 {
    margin: 1rem 0 0.25rem;
    font-size: 0.875rem;
    color: var(--muted);
  }

  .file-only {
    margin: 0;
    padding: 0;
    list-style: none;
  }

  code,
  pre {
    font-family: var(--mono);
  }

  pre {
    margin: 0;
    padding: 0.75rem;
    overflow-x: auto;
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: var(--radius);
  }
</style>
