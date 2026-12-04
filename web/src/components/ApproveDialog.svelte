<!-- Asks the user to compare a PENDING node's join code with the one its
     machine shows, to choose its priority, and to approve or reject it
     (spec §11). -->
<script lang="ts">
  import { Code, type Client } from "@connectrpc/connect";
  import { onMount, untrack } from "svelte";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { Priority } from "../gen/homestead/v1/records_pb";
  import { errorText, type Meanings } from "../lib/api";
  import { machine, priorityChoices, priorityMeaning, priorityName } from "../lib/format";
  import type { HeldNode } from "../lib/state.svelte";

  let {
    node,
    nodes,
    onclose,
  }: { node: HeldNode; nodes: Client<typeof NodesService>; onclose: () => void } = $props();

  // public.proto: Approve and Reject are NotFound when no PENDING node has the id.
  const MEANINGS: Meanings = {
    [Code.NotFound]: "This node is no longer waiting for approval.",
  };

  const uid = $props.id();
  let dialog: HTMLDialogElement;
  // The dialog offers the server's default first (spec §11, "Default priority").
  let priority = $state(untrack(() => node.defaultPriority));
  let busy = $state(false);
  let error = $state<string | null>(null);

  onMount(() => dialog.showModal());

  async function decide(call: () => Promise<unknown>): Promise<void> {
    busy = true;
    error = null;
    try {
      await call();
      dialog.close();
    } catch (err) {
      error = errorText(err, MEANINGS);
    } finally {
      busy = false;
    }
  }
</script>

<dialog bind:this={dialog} {onclose} aria-labelledby="{uid}-title">
  <h2 id="{uid}-title">Approve <bdi>{node.name}</bdi>?</h2>
  <p>Approve it only if the joining machine shows the same code:</p>
  <p class="join-code">{node.joinCode}</p>
  <p class="machine">
    <bdi>{node.hostname}</bdi>: <bdi>{machine(node.facts)}</bdi>
  </p>

  <label for="{uid}-priority">Priority</label>
  <select id="{uid}-priority" bind:value={priority} disabled={busy}>
    {#each priorityChoices as choice (choice)}
      <option value={choice}>{priorityName(choice)}</option>
    {/each}
  </select>
  <p class="hint">{priorityMeaning(priority)}</p>
  {#if node.facts.battery && node.defaultPriority === Priority.NEVER}
    <p class="hint">
      This machine has a battery, so never is suggested: a leader-eligible node holds the whole store and can decrypt
      it, and a laptop leaves the house.
    </p>
  {/if}

  {#if error}<p class="error" role="alert"><bdi>{error}</bdi></p>{/if}

  <div class="actions">
    <button type="button" disabled={busy} onclick={() => dialog.close()}>Cancel</button>
    <button type="button" class="danger" disabled={busy} onclick={() => decide(() => nodes.reject({ id: node.id }))}>
      Reject
    </button>
    <button
      type="button"
      class="primary"
      disabled={busy}
      onclick={() => decide(() => nodes.approve({ id: node.id, priority }))}
    >
      Approve
    </button>
  </div>
</dialog>

<style>
  .join-code {
    margin: 0.5rem 0 1rem;
    font-family: var(--mono);
    font-size: 2rem;
    letter-spacing: 0.2em;
  }

  .machine {
    color: var(--muted);
  }
</style>
