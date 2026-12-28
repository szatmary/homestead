<!-- The Workloads list (spec §6.8, §5.10): every container by name, with its
     image, a dot for each node it is assigned, how many of its copies run,
     and a note when any node failed or cannot run it. A row opens the
     container's page. -->
<script lang="ts">
  import WorkloadDots from "../components/WorkloadDots.svelte";
  import { workloadHref } from "../lib/route";
  import { runningWords, trouble } from "../lib/workload";
  import type { HeldView } from "../lib/workloads.svelte";

  // undefined until the first view arrives.
  let { view }: { view: HeldView | undefined } = $props();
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
          <span class="name">
            <bdi>{w.name}</bdi>
            {#if w.fields.group}<span class="group"><bdi>{w.fields.group}</bdi></span>{/if}
          </span>
          <span class="image"><bdi>{w.fields.image}</bdi></span>
          <WorkloadDots nodes={w.nodes} />
          <span class="count">{runningWords(w)}</span>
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
    grid-template-columns: minmax(6rem, 10rem) minmax(8rem, 1fr) auto 12rem 7rem;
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

  .group {
    display: block;
    color: var(--muted);
    font-size: 0.8125rem;
    font-weight: normal;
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
