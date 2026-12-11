<!-- The node page's Settings: the form that renames an APPROVED node and
     sets its priority (NodesService.Update), and its Store CA box. The box
     asks first and changes at once; the form shows the node's own values
     until the user changes one, and sends only what changed. A node that does
     not store the CA has no priority to choose. A node that stores it on a
     disk that isn't encrypted has the warning right under the box. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { NodesService } from "../../gen/homestead/v1/public_pb";
  import { Priority } from "../../gen/homestead/v1/records_pb";
  import StoreCaBox from "../../components/StoreCaBox.svelte";
  import { Call } from "../../lib/call.svelte";
  import {
    CA_ON_PLAIN_DISK_DETAIL,
    CA_ON_PLAIN_DISK_WARNING,
    caOnPlainDisk,
    priorityChoices,
    priorityMeaning,
    priorityName,
  } from "../../lib/format";
  import { unconfirmed, UPDATE } from "../../lib/outcomes";
  import type { HeldNode } from "../../lib/state.svelte";

  let { node, nodes }: { node: HeldNode; nodes: Client<typeof NodesService> } = $props();

  const uid = $props.id();
  const call = new Call(UPDATE);

  let draftName = $state<string | null>(null);
  let draftPriority = $state<Priority | null>(null);
  const nameChange = $derived(draftName !== null && draftName !== node.name ? draftName : undefined);
  const stores = $derived(node.priority !== Priority.NEVER);
  const priorityChange = $derived(
    stores && draftPriority !== null && draftPriority !== node.priority ? draftPriority : undefined,
  );
  let saved = $state<string | null>(null);

  function save(event: SubmitEvent): void {
    event.preventDefault();
    saved = null;
    void call.run(
      () => nodes.update({ id: node.id, name: nameChange, priority: priorityChange }),
      ({ confirmed }) => {
        draftName = null;
        draftPriority = null;
        saved = confirmed ? "Saved." : unconfirmed("change");
      },
    );
  }
</script>

<form onsubmit={save}>
  <label for="{uid}-name">Name</label>
  <input
    id="{uid}-name"
    bind:value={() => draftName ?? node.name, (v) => (draftName = v)}
    disabled={call.running}
  />
  <!-- The label is beside the box, not around it: the box's dialog must sit
       outside any label (StoreCaBox). A click on it clicks the box. -->
  <div class="store-ca">
    <StoreCaBox
      id="{uid}-store-ca"
      {node}
      {nodes}
      describedby={caOnPlainDisk(node) ? `${uid}-ca-warning` : undefined}
      disabled={call.running}
    />
    <label for="{uid}-store-ca">Store CA</label>
  </div>
  {#if caOnPlainDisk(node)}
    <div class="banner detail" id="{uid}-ca-warning" title={CA_ON_PLAIN_DISK_DETAIL}>
      <span aria-hidden="true">⚠</span>
      <p>{CA_ON_PLAIN_DISK_WARNING}</p>
    </div>
  {/if}
  {#if stores}
    <label for="{uid}-priority">Priority</label>
    <select
      id="{uid}-priority"
      bind:value={() => draftPriority ?? node.priority, (v) => (draftPriority = v)}
      disabled={call.running}
    >
      {#each priorityChoices as choice (choice)}
        <option value={choice}>{priorityName(choice)}</option>
      {/each}
    </select>
  {/if}
  <p class="hint">{priorityMeaning(stores ? (draftPriority ?? node.priority) : node.priority)}</p>
  {#if call.error}<p class="error" role="alert"><bdi>{call.error}</bdi></p>{/if}
  {#if saved}<p role="status">{saved}</p>{/if}
  <button
    type="submit"
    class="primary"
    disabled={call.running || (nameChange === undefined && priorityChange === undefined)}
  >
    {call.running ? "Saving…" : "Save"}
  </button>
</form>

<style>
  .store-ca {
    margin: 0.75rem 0 0.25rem;
  }

  .store-ca label {
    display: inline;
  }

  /* A warning with more in its tooltip. */
  .detail {
    cursor: help;
  }
</style>
