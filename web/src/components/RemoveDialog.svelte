<!-- Removes an APPROVED node for good (spec §12, "Leaving and removal"). For a
     leader-eligible node it states the two things removal does not undo. -->
<script lang="ts">
  import { Code, type Client } from "@connectrpc/connect";
  import { onMount } from "svelte";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { errorText, type Meanings } from "../lib/api";
  import type { HeldNode } from "../lib/state.svelte";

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

  // public.proto: NodesService.Remove's table of outcomes.
  const MEANINGS: Meanings = {
    [Code.Aborted]: "The leader's hand-off timed out, so nothing changed. You can try again.",
    [Code.FailedPrecondition]: "This is the last leader-eligible node, so it cannot be removed.",
    [Code.NotFound]: "This node is no longer an approved member.",
  };

  const uid = $props.id();
  let dialog: HTMLDialogElement;
  let busy = $state(false);
  let error = $state<string | null>(null);
  // The leader's removal is written, and no other node has confirmed it yet.
  let unconfirmed = $state(false);

  onMount(() => dialog.showModal());

  async function remove(): Promise<void> {
    busy = true;
    error = null;
    try {
      const { confirmed } = await nodes.remove({ id: node.id });
      if (confirmed) {
        dialog.close();
        onremoved();
      } else {
        unconfirmed = true;
      }
    } catch (err) {
      error = errorText(err, MEANINGS);
    } finally {
      busy = false;
    }
  }
</script>

<dialog bind:this={dialog} {onclose} aria-labelledby="{uid}-title">
  <h2 id="{uid}-title">Remove <bdi>{node.name}</bdi>?</h2>
  {#if unconfirmed}
    <p role="status">
      The removal is recorded and waiting for another node to confirm it. It finishes on its own; you do not need to try
      again.
    </p>
    <div class="actions">
      <button type="button" class="primary" onclick={() => dialog.close()}>Close</button>
    </div>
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

    {#if error}<p class="error" role="alert"><bdi>{error}</bdi></p>{/if}

    <div class="actions">
      <button type="button" disabled={busy} onclick={() => dialog.close()}>Cancel</button>
      <button type="button" class="danger" disabled={busy} onclick={remove}>Remove</button>
    </div>
  {/if}
</dialog>

<style>
  .warnings li {
    margin-bottom: 0.5rem;
    color: var(--warn-text);
  }
</style>
