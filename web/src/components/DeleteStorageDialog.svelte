<!-- Deletes the paired storage a node keeps for a container that no longer
     uses it: the stored data goes for good. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { KeptStorage, WorkloadsService } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import { DELETE_STORAGE } from "../lib/outcomes";
  import CallDialog from "./CallDialog.svelte";

  let {
    kept,
    nodeName,
    workloads,
    onclose,
  }: {
    kept: KeptStorage;
    nodeName: string;
    workloads: Client<typeof WorkloadsService>;
    onclose: () => void;
  } = $props();

  const call = new Call(DELETE_STORAGE);
  let frame: ReturnType<typeof CallDialog>;

  function deleteStorage(): void {
    void call.run(
      () => workloads.deleteStorage({ id: kept.id }),
      () => frame.close(),
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}Delete the stored data of <bdi>{kept.container}</bdi> on <bdi>{nodeName}</bdi>?{/snippet}

  <p>The data is deleted for good.</p>

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="button" class="danger" disabled={call.running} onclick={deleteStorage}>
      {call.running ? "Deleting…" : "Delete"}
    </button>
  {/snippet}
</CallDialog>
