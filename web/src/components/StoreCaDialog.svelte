<!-- Asks before a node's Store CA box changes (spec §7.5), naming what the
     change does, and makes the call (NodesService.Update). Turning the box on
     gives the node normal priority; turning it off gives it never. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { untrack } from "svelte";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { DiskEncryption, Priority } from "../gen/homestead/v1/records_pb";
  import { Call } from "../lib/call.svelte";
  import { UPDATE, unconfirmed } from "../lib/outcomes";
  import type { HeldNode } from "../lib/state.svelte";
  import CallDialog from "./CallDialog.svelte";

  let {
    node,
    nodes,
    onclose,
  }: { node: HeldNode; nodes: Client<typeof NodesService>; onclose: () => void } = $props();

  const call = new Call(UPDATE);
  let frame: ReturnType<typeof CallDialog>;
  // The box as it was when the dialog opened: the change is its opposite.
  const turningOn = untrack(() => node.priority === Priority.NEVER);
  // The leader's change is written, and no other node has confirmed it yet.
  let waiting = $state(false);

  function change(): void {
    void call.run(
      () => nodes.update({ id: node.id, priority: turningOn ? Priority.NORMAL : Priority.NEVER }),
      ({ confirmed }) => {
        if (!confirmed) {
          waiting = true;
          return;
        }
        frame.close();
      },
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}{turningOn ? "Store the CA on" : "Stop storing the CA on"} <bdi>{node.name}</bdi>?{/snippet}

  {#if waiting}
    <p role="status">{unconfirmed("change")}</p>
  {:else if turningOn}
    <p>
      <bdi>{node.name}</bdi> will keep a copy of the store and the key to the cluster's secrets on its disk.
    </p>
    {#if node.diskEncryption !== DiskEncryption.ENCRYPTED}
      <p class="warning">Its disk isn't encrypted: anyone who takes the disk can read them.</p>
    {/if}
  {:else}
    <p><bdi>{node.name}</bdi> will delete its copy of the store, and stop being able to lead.</p>
  {/if}

  {#snippet actions()}
    {#if waiting}
      <button type="button" class="primary" onclick={() => frame.close()}>Close</button>
    {:else}
      <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
      <button type="button" class="primary" disabled={call.running} onclick={change}>
        {#if call.running}Saving…{:else}{turningOn ? "Turn on" : "Turn off"}{/if}
      </button>
    {/if}
  {/snippet}
</CallDialog>

<style>
  .warning {
    color: var(--warn-text);
  }
</style>
