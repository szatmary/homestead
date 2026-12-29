<!-- Removes an APPROVED node for good (spec §12, "Leaving and removal"). For a
     leader-eligible node it states the two things removal does not undo. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { REMOVE_TIMEOUT_MS } from "../lib/api";
  import { Call } from "../lib/call.svelte";
  import { notMoved, REMOVE, unconfirmed } from "../lib/outcomes";
  import type { HeldNode } from "../lib/state.svelte";
  import CallDialog from "./CallDialog.svelte";

  let {
    node,
    nodes,
    onclose,
    onremoved,
  }: {
    node: HeldNode;
    nodes: Client<typeof NodesService>;
    onclose: () => void;
    onremoved: () => void;
  } = $props();

  const call = new Call(REMOVE);
  let frame: ReturnType<typeof CallDialog>;
  // The leader's removal is written, and no other node has confirmed it yet.
  let waiting = $state(false);

  // Without force, the cluster first moves the charge of the Cluster folders
  // whose copy in charge is the node's to other copies; with force, it
  // removes the node at once, as Remove anyway does once one didn't move.
  function remove(force: boolean): void {
    void call.run(
      () => nodes.remove({ id: node.id, force }, { timeoutMs: REMOVE_TIMEOUT_MS }),
      ({ confirmed }) => {
        if (!confirmed) {
          waiting = true;
          return;
        }
        frame.close();
        onremoved();
      },
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}Remove <bdi>{node.name}</bdi>?{/snippet}

  {#if waiting}
    <p role="status">{unconfirmed("removal")}</p>
  {:else}
    <p>
      This takes it out of the cluster for good. Its peers drop it at once, and the machine deletes its certificate,
      store and identity when it next reaches one of them.
    </p>
    {#if node.leader}
      <p>It leads the cluster, so it hands off to another leader-eligible node first.</p>
    {/if}
    {#if node.ranked}
      <p>It is leader-eligible, so it has held the store. Removing it does not undo two things:</p>
      <ul class="warnings">
        <li>It still knows every secret value it could read before removal. Change those secrets.</li>
        <li>
          It still knows the CA key, so it could present a certificate that your browsers accept for homestead.local,
          and capture the admin password if it is on the same network. Closing that needs a new CA, which Homestead
          cannot make yet.
        </li>
      </ul>
    {/if}
  {/if}

  {#snippet actions()}
    {#if waiting}
      <button type="button" class="primary" onclick={() => frame.close()}>Close</button>
    {:else}
      <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
      {#if call.failure && notMoved(call.failure)}
        <button type="button" class="danger" disabled={call.running} onclick={() => remove(true)}>
          {call.running ? "Removing…" : "Remove anyway"}
        </button>
      {:else}
        <button type="button" class="danger" disabled={call.running} onclick={() => remove(false)}>
          {call.running ? "Removing…" : "Remove"}
        </button>
      {/if}
    {/if}
  {/snippet}
</CallDialog>

<style>
  .warnings li {
    margin-bottom: 0.5rem;
    color: var(--warn-text);
  }
</style>
