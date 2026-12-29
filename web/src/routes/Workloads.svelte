<!-- The Containers list (spec §6.8, §5.10): the containers on each host, by
     its name, each by name with its image, links to the web pages it serves
     there, and its state there. A container with copies on several hosts is
     under each. Last come those with a copy no host takes, and why. A row
     opens the container's page, but for its other links. -->
<script lang="ts">
  import ImageName from "../components/ImageName.svelte";
  import WebLinks from "../components/WebLinks.svelte";
  import type { WorkloadLink } from "../gen/homestead/v1/public_pb";
  import { WorkloadState } from "../gen/homestead/v1/records_pb";
  import { nodeHref, workloadHref } from "../lib/route";
  import { byHost, notPlaced, runningWords, stateWords, whyShort } from "../lib/workload";
  import type { HeldView, HeldWorkload } from "../lib/workloads.svelte";

  // undefined until the first view arrives.
  let { view }: { view: HeldView | undefined } = $props();
  const unplaced = $derived(notPlaced(view?.workloads ?? []));
</script>

{#snippet row(w: HeldWorkload, state: WorkloadState | undefined, links: WorkloadLink[], words: string, note: string)}
  <li class="row">
    <span class="name">
      <a href={workloadHref(w.name)}><bdi>{w.name}</bdi></a>
      {#if w.fields.group}<span class="group"><bdi>{w.fields.group}</bdi></span>{/if}
    </span>
    <span class="image"><ImageName image={w.fields.image} /></span>
    <span class="links"><WebLinks {links} /></span>
    <span class="state">
      <span
        class="dot"
        class:running={state === WorkloadState.RUNNING}
        class:starting={state === WorkloadState.STARTING || state === WorkloadState.BLOCKED}
        class:failed={state === WorkloadState.FAILED}
      ></span>
      <span>{words}{#if note}<span class="note">{note}</span>{/if}</span>
    </span>
  </li>
{/snippet}

<div class="head">
  <h1>Containers</h1>
  <a class="button primary" href="#/containers/new">New container</a>
</div>

{#if view === undefined}
  <p class="hint">Loading…</p>
{:else if view.workloads.length === 0}
  <p class="hint">No containers yet.</p>
{:else}
  {#each byHost(view.workloads) as host (host.id)}
    <section aria-labelledby={`host-${host.id}`}>
      <h2 id={`host-${host.id}`}><a href={nodeHref(host.id)}><bdi>{host.name}</bdi></a></h2>
      <ul>
        {#each host.containers as { w, on } (w.name)}
          {@render row(w, w.stopped ? undefined : on.state, on.links, stateWords(w, on), "")}
        {/each}
      </ul>
    </section>
  {/each}
  {#if unplaced.length > 0}
    <section aria-labelledby="host-none">
      <h2 id="host-none">Not placed</h2>
      <ul>
        {#each unplaced as w (w.name)}
          {@render row(w, undefined, [], runningWords(w), whyShort(w).map((why) => why.reason).join(", "))}
        {/each}
      </ul>
    </section>
  {/if}
{/if}

<style>
  .head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 1rem;
  }

  h2 {
    margin: 1.25rem 0 0;
    font-size: 1.125rem;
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
    grid-template-columns: minmax(5rem, 9rem) minmax(7rem, 1.5fr) minmax(0, 1fr) 11rem;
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

  /* Above the row's link. */
  .links :global(a) {
    position: relative;
    z-index: 1;
  }

  .links {
    display: flex;
    flex-wrap: wrap;
    gap: 0.35rem;
    overflow-wrap: anywhere;
  }

  .state {
    display: flex;
    gap: 0.35rem;
    align-items: baseline;
  }

  .dot {
    flex: none;
    width: 0.65rem;
    height: 0.65rem;
    border-radius: 50%;
    border: 2px solid var(--muted);
  }

  .dot.running {
    background: var(--ok);
    border-color: var(--ok);
  }

  .dot.starting {
    background: var(--warn);
    border-color: var(--warn);
  }

  .dot.failed {
    background: var(--bad);
    border-color: var(--bad);
  }

  .note {
    display: block;
    color: var(--warn-text);
    font-size: 0.875rem;
  }

  @media (max-width: 700px) {
    .row {
      grid-template-columns: 1fr 1fr;
    }
  }
</style>
