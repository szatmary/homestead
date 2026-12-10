<!-- The nodes overview (spec §7.5): every APPROVED node, by name, with its
     role, disk and Store CA box. A node's name opens its page. The Nodes page
     shows it alone; the Overview shows it under its banners. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import NodeRow from "../components/NodeRow.svelte";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { NodeState } from "../gen/homestead/v1/records_pb";
  import type { ClusterStore } from "../lib/state.svelte";

  let {
    store,
    nodes,
    heading,
  }: { store: ClusterStore; nodes: Client<typeof NodesService>; heading: "h1" | "h2" } = $props();

  const approved = $derived(store.ordered.filter((n) => n.state === NodeState.APPROVED));
</script>

<section>
  <svelte:element this={heading} class="title">Nodes</svelte:element>
  <ul>
    <li class="head" aria-hidden="true">
      <span></span>
      <span>Name</span>
      <span>Role</span>
      <span>Disk</span>
      <span>Store CA</span>
      <span>Version</span>
      <span>Usage</span>
    </li>
    {#each approved as node (node.id)}
      <li><NodeRow {node} {nodes} history={store.samplesOf(node.id)} /></li>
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

  /* The columns of the header and of every row (NodeRow): state dot, name,
     role, disk, Store CA, version, usage, and the CPU trend. */
  section {
    --node-columns: 1rem minmax(6rem, 10rem) 6.5rem 6.5rem 5rem 8rem 1fr 7rem;
  }

  ul {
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
    gap: 0.25rem 0.75rem;
    padding: 0.4rem 0.75rem;
    font-size: 0.75rem;
    letter-spacing: 0.06em;
    text-transform: uppercase;
    color: var(--muted);
  }

  @media (max-width: 700px) {
    .head {
      display: none;
    }
  }

  li + li {
    border-top: 1px solid var(--border);
  }
</style>
