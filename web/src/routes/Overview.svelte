<!-- The home page, which answers "is anything wrong?": a banner for each
     PENDING node, one when there is no leader or a pair is skewed, the
     Doctor's tally, then the node list (spec §16, §6.8). -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import ApproveDialog from "../components/ApproveDialog.svelte";
  import PendingBanner from "../components/PendingBanner.svelte";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { NodeState } from "../gen/homestead/v1/records_pb";
  import { doctorTally } from "../lib/doctor";
  import type { ClusterStore, HeldNode } from "../lib/state.svelte";
  import Nodes from "./Nodes.svelte";

  let { store, nodes }: { store: ClusterStore; nodes: Client<typeof NodesService> } = $props();

  const pending = $derived(store.ordered.filter((n) => n.state === NodeState.PENDING));
  const doctor = $derived(doctorTally(store.nodes.values()));
  // The node as it was when the user chose Review. The dialog keeps it until
  // it closes, even once Watch shows the node approved, rejected or gone, so
  // that the outcome of its call is always shown.
  let reviewing = $state.raw<HeldNode | null>(null);
</script>

<h1 class="visually-hidden">Overview</h1>

{#each pending as node (node.id)}
  <PendingBanner {node} onreview={() => (reviewing = node)} />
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

<p class="doctor">
  <a href="#/doctor">
    {#if doctor.problems === 0}
      Doctor: all checks pass
    {:else}
      Doctor: {doctor.problems} {doctor.problems === 1 ? "problem" : "problems"} on {doctor.nodes}
      {doctor.nodes === 1 ? "node" : "nodes"}
    {/if}
  </a>
</p>

<Nodes {store} {nodes} heading="h2" />

{#if reviewing}
  <ApproveDialog node={reviewing} {nodes} onclose={() => (reviewing = null)} />
{/if}

<style>
  .doctor {
    margin: 0.5rem 0;
  }

  .problems {
    flex: 1;
  }
</style>
