<!-- The Containers list (spec §6.8, §5.10): every container by name, with its
     image, the nodes its copies are on, each with links to the web pages it
     serves there, how many copies run, and a note when a node failed or
     cannot run it, or why no node takes it. A row opens the container's page,
     but for its other links. -->
<script lang="ts">
  import ImageName from "../components/ImageName.svelte";
  import WorkloadMachines from "../components/WorkloadMachines.svelte";
  import { workloadHref } from "../lib/route";
  import { machines, rowNote, runningWords } from "../lib/workload";
  import type { HeldView } from "../lib/workloads.svelte";

  // undefined until the first view arrives.
  let { view }: { view: HeldView | undefined } = $props();
</script>

<div class="head">
  <h1>Containers</h1>
  <a class="button primary" href="#/containers/new">New container</a>
</div>

{#if view === undefined}
  <p class="hint">Loading…</p>
{:else if view.workloads.length === 0}
  <p class="hint">No containers yet.</p>
{:else}
  <ul>
    {#each view.workloads as w (w.name)}
      {@const note = rowNote(w)}
      <li class="row">
        <span class="name">
          <a href={workloadHref(w.name)}><bdi>{w.name}</bdi></a>
          {#if w.fields.group}<span class="group"><bdi>{w.fields.group}</bdi></span>{/if}
        </span>
        <span class="image"><ImageName image={w.fields.image} /></span>
        <WorkloadMachines nodes={machines(w)} />
        <span class="count">{runningWords(w)}</span>
        {#if note}<span class="note">{note}</span>{/if}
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

  /* The name's link covers the row; the others lie above it. */
  .row {
    position: relative;
    display: grid;
    grid-template-columns: minmax(5rem, 9rem) minmax(7rem, 1fr) minmax(0, 1fr) 11rem 6rem;
    align-items: center;
    gap: 0.25rem 0.75rem;
    padding: 0.6rem 0.75rem;
  }

  .row:first-child {
    border-radius: var(--radius) var(--radius) 0 0;
  }

  .row:last-child {
    border-radius: 0 0 var(--radius) var(--radius);
  }

  .row:hover {
    background: var(--hover);
  }

  .name {
    font-weight: 600;
    overflow-wrap: anywhere;
  }

  .name a {
    color: inherit;
    text-decoration: none;
  }

  .name a::after {
    content: "";
    position: absolute;
    inset: 0;
  }

  .group {
    display: block;
    color: var(--muted);
    font-size: 0.8125rem;
    font-weight: normal;
  }

  .image {
    color: var(--muted);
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

    .row > :global(.machines) {
      grid-column: 1 / -1;
    }
  }
</style>
