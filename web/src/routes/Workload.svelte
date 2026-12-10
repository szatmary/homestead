<!-- One container's page (spec §6.8): its image, placement and how many nodes
     run it; a row for each node with its state, how long it has been up, its
     restarts and links to open it; and its definition on read-only Form and
     File tabs. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { onMount } from "svelte";
  import DefinitionTabs from "../components/DefinitionTabs.svelte";
  import NoContainer from "../components/NoContainer.svelte";
  import RemoveWorkloadDialog from "../components/RemoveWorkloadDialog.svelte";
  import type { WorkloadsService } from "../gen/homestead/v1/public_pb";
  import { WorkloadState } from "../gen/homestead/v1/records_pb";
  import type { Tab } from "../lib/definition";
  import { placementWords, secondsUntil, upFor, workloadStateName } from "../lib/format";
  import { workloadEditHref } from "../lib/route";
  import { runningOn } from "../lib/workload";
  import type { HeldView, HeldWorkload } from "../lib/workloads.svelte";

  // view is undefined until the first view arrives.
  let {
    view,
    workloads,
    name,
  }: { view: HeldView | undefined; workloads: Client<typeof WorkloadsService>; name: string } = $props();

  const workload = $derived(view?.workloads.find((w) => w.name === name));

  // The clock that "Up for" and "trying again" count against.
  let now = $state.raw(new Date());
  onMount(() => {
    const tick = setInterval(() => (now = new Date()), 1000);
    return () => clearInterval(tick);
  });

  let tab = $state<Tab>("form");

  // The container as it was when the user opened the dialog; the dialog keeps
  // it until it closes, even once Watch shows the container gone.
  let removing = $state.raw<HeldWorkload | null>(null);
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
      <p class="hint">{placementWords(fields.placement)}</p>
      <p>running on {runningOn(workload)} of {workload.nodes.length} nodes</p>
    </div>
    <div class="buttons">
      <a class="button" href={workloadEditHref(workload.name)}>Edit</a>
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
          <td><bdi>{on.nodeName}</bdi></td>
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

  <section class="page-section">
    <h2>Definition</h2>
    <DefinitionTabs selected={tab} onselect={(t) => (tab = t)}>
      {#if tab === "form"}
        <dl>
          <dt>Image</dt>
          <dd><bdi>{fields.image}</bdi></dd>
          <dt>Command</dt>
          <dd>{#if fields.command}<code><bdi>{fields.command}</bdi></code>{:else}the image's own{/if}</dd>
          <dt>Ports</dt>
          <dd>
            <!-- Unkeyed: a file may publish one host port twice, which Podman
                 then refuses, and this page is where the user looks. -->
            {#each fields.ports as p}
              <div>{p.host} → {p.container}/{p.protocol}</div>
            {:else}
              none
            {/each}
          </dd>
          <dt>Environment</dt>
          <dd>
            <!-- Unkeyed: a file may set one variable twice; the last wins. -->
            {#each fields.environment as e}
              <div><code><bdi>{e.key}={e.value}</bdi></code></div>
            {:else}
              none
            {/each}
          </dd>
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

{#if removing}
  <RemoveWorkloadDialog
    workload={removing}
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
    color: var(--warn-text);
    font-size: 0.875rem;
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
