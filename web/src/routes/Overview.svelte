<!-- The home page, which answers "is anything wrong?": a banner for each
     PENDING node, one when there is no leader or a pair is skewed, then the
     node list (spec §16). -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import ApproveDialog from "../components/ApproveDialog.svelte";
  import PendingBanner from "../components/PendingBanner.svelte";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { NodeState } from "../gen/homestead/v1/records_pb";
  import type { ClusterStore } from "../lib/state.svelte";
  import Nodes from "./Nodes.svelte";

  let { store, nodes }: { store: ClusterStore; nodes: Client<typeof NodesService> } = $props();

  const pending = $derived(store.ordered.filter((n) => n.state === NodeState.PENDING));
  let reviewingId = $state<string | null>(null);
  // The dialog closes by itself once its node is no longer PENDING.
  const reviewing = $derived(pending.find((n) => n.id === reviewingId));
</script>

<h1 class="visually-hidden">Overview</h1>

{#each pending as node (node.id)}
  <PendingBanner {node} onreview={() => (reviewingId = node.id)} />
{/each}

{#if store.leaderId === "" || store.skewedPairs.length > 0}
  <div class="banner">
    <span aria-hidden="true">⚠</span>
    <div class="problems">
      {#if store.leaderId === ""}
        <p>No leader: changes to the cluster fail until a leader-eligible node can lead.</p>
      {/if}
      {#each store.skewedPairs as pair (`${pair.nodeAId} ${pair.nodeBId}`)}
        <p>
          The clocks of <bdi>{store.named(pair.nodeAId).name}</bdi> and <bdi>{store.named(pair.nodeBId).name}</bdi> are
          more than 10 minutes apart, so the two share no records until they agree.
        </p>
      {/each}
    </div>
  </div>
{/if}

<Nodes {store} heading="h2" />

{#if reviewing}
  <ApproveDialog node={reviewing} {nodes} onclose={() => (reviewingId = null)} />
{/if}

<style>
  .problems {
    flex: 1;
  }
</style>
