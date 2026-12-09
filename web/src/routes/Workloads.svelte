<!-- The Workloads list (spec §6.8): every container by name, with its image,
     a dot for each node, how many nodes run it, and a note when any node
     failed or cannot run it. A row opens the container's page. -->
<script lang="ts">
  import WorkloadDots from "../components/WorkloadDots.svelte";
  import type { WorkloadsView } from "../gen/homestead/v1/public_pb";
  import { required } from "../lib/api";
  import { workloadHref } from "../lib/route";
  import { runningOn, trouble } from "../lib/workload";

  // undefined until the first view arrives.
  let { view }: { view: WorkloadsView | undefined } = $props();
</script>

<div class="head">
  <h1>Workloads</h1>
  <a class="button primary" href="#/workloads/new">New container</a>
</div>

{#if view === undefined}
  <p class="hint">Loading…</p>
{:else if view.workloads.length === 0}
  <p class="hint">No containers yet.</p>
{:else}
  <ul>
    {#each view.workloads as w (w.name)}
      {@const note = trouble(w)}
      <li>
        <a class="row" href={workloadHref(w.name)}>
          <span class="name"><bdi>{w.name}</bdi></span>
          <span class="image"><bdi>{required(w.fields, `the fields of ${w.name}`).image}</bdi></span>
          <WorkloadDots nodes={w.nodes} />
          <span class="count">running on {runningOn(w)} of {w.nodes.length}</span>
          {#if note}<span class="note">{note}</span>{/if}
        </a>
      </li>
    {/each}
  </ul>
{/if}

<style>
  .head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 1rem;
  }

  ul {
    margin: 0.5rem 0 0;
    padding: 0;
    list-style: none;
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: var(--radius);
  }

  li + li {
    border-top: 1px solid var(--border);
  }

  .row {
    display: grid;
    grid-template-columns: minmax(6rem, 10rem) minmax(8rem, 1fr) auto 9rem 7rem;
    align-items: center;
    gap: 0.25rem 0.75rem;
    padding: 0.6rem 0.75rem;
    color: inherit;
    text-decoration: none;
    border-radius: var(--radius);
  }

  .row:hover {
    background: var(--hover);
  }

  .name {
    font-weight: 600;
    overflow-wrap: anywhere;
  }

  .image {
    color: var(--muted);
    overflow-wrap: anywhere;
  }

  .count {
    font-variant-numeric: tabular-nums;
  }

  .note {
    color: var(--warn-text);
    font-size: 0.875rem;
  }

  @media (max-width: 700px) {
    .row {
      grid-template-columns: 1fr auto;
    }
  }
</style>
