<!-- The node list: every APPROVED node, by name. A row opens the node's page.
     The Nodes page shows it alone; the Overview shows it under its banners. -->
<script lang="ts">
  import NodeRow from "../components/NodeRow.svelte";
  import { NodeState } from "../gen/homestead/v1/records_pb";
  import type { ClusterStore } from "../lib/state.svelte";

  let { store, heading }: { store: ClusterStore; heading: "h1" | "h2" } = $props();

  const approved = $derived(store.ordered.filter((n) => n.state === NodeState.APPROVED));
</script>

<section>
  <svelte:element this={heading} class="title">Nodes</svelte:element>
  <ul>
    {#each approved as node (node.id)}
      <li><NodeRow {node} history={store.samplesOf(node.id)} /></li>
    {/each}
  </ul>
</section>

<style>
  .title {
    margin: 1rem 0 0.5rem;
    font-size: 0.875rem;
    font-weight: 700;
    letter-spacing: 0.08em;
    text-transform: uppercase;
    color: var(--muted);
  }

  ul {
    margin: 0;
    padding: 0;
    list-style: none;
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: var(--radius);
  }

  li + li {
    border-top: 1px solid var(--border);
  }
</style>
