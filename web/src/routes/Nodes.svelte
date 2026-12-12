<!-- The Nodes page (spec §7.5): every APPROVED node, by name, one line each:
     its role, version and disk encryption, and its usage. A node's name opens
     its page, where its settings are. -->
<script lang="ts">
  import NodeRow from "../components/NodeRow.svelte";
  import type { ClusterStore } from "../lib/state.svelte";

  let { store }: { store: ClusterStore } = $props();
</script>

<h1>Nodes</h1>
<ul>
  <li class="head" aria-hidden="true">
    <span></span>
    <span>Name</span>
    <span>Role</span>
    <span>Version</span>
    <span>Disk encryption</span>
    <span class="cpu">CPU</span>
    <span>Memory</span>
    <span>Disk use</span>
    <span>GPU</span>
  </li>
  {#each store.approved as node (node.id)}
    <li><NodeRow {node} history={store.samplesOf(node.id)} /></li>
  {/each}
</ul>

<style>
  /* The columns of the header and of every row (NodeRow): state dot, name,
     role, version, disk encryption, CPU and its trend, memory, disk use and
     GPU. 53.25rem in all with the gaps, 54.75rem with the rows' padding: a
     list under 55rem wraps each row (NodeRow's container query). Memory fits
     "999M of 999M" and "100G of 128G" on one line. */
  ul {
    --node-columns: 0.75rem minmax(6rem, 1fr) 6.75rem 7rem 8rem 3rem 3.5rem 7rem 3.75rem 3rem;
    --node-gap: 0.5rem;
    container: nodes / inline-size;
    margin: 0;
    padding: 0;
    list-style: none;
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: var(--radius);
  }

  .head {
    display: grid;
    grid-template-columns: var(--node-columns);
    align-items: end;
    gap: 0.25rem var(--node-gap);
    padding: 0.5rem 0.75rem;
    font-size: 0.8125rem;
    font-weight: 600;
    color: var(--muted);
  }

  .head .cpu {
    grid-column: span 2;
  }

  @container nodes (max-width: 55rem) {
    .head {
      display: none;
    }
  }

  li + li {
    border-top: 1px solid var(--border);
  }
</style>
