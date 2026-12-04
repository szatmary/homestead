<!-- The form that renames an APPROVED node and sets its priority
     (NodesService.Update). It shows the node's own values until the user
     changes one, and sends only what changed. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { NodesService } from "../../gen/homestead/v1/public_pb";
  import type { Priority } from "../../gen/homestead/v1/records_pb";
  import { Call } from "../../lib/call.svelte";
  import { priorityChoices, priorityMeaning, priorityName } from "../../lib/format";
  import { unconfirmed, UPDATE } from "../../lib/outcomes";
  import type { HeldNode } from "../../lib/state.svelte";

  let { node, nodes }: { node: HeldNode; nodes: Client<typeof NodesService> } = $props();

  const uid = $props.id();
  const call = new Call(UPDATE);

  let draftName = $state<string | null>(null);
  let draftPriority = $state<Priority | null>(null);
  const nameChange = $derived(draftName !== null && draftName !== node.name ? draftName : undefined);
  const priorityChange = $derived(
    draftPriority !== null && draftPriority !== node.priority ? draftPriority : undefined,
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
  <p class="hint">{priorityMeaning(draftPriority ?? node.priority)}</p>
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
