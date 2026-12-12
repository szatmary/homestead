<!-- Removes a container: every node then stops it and removes it. It names
     the container and the number of nodes running it. A container with
     paired storage offers to delete the stored data too, which stays on its
     node otherwise. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { Workload, WorkloadsService } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import { REMOVE_WORKLOAD } from "../lib/outcomes";
  import { runningOn } from "../lib/workload";
  import CallDialog from "./CallDialog.svelte";

  let {
    workload,
    storageNode,
    workloads,
    onclose,
    onremoved,
  }: {
    workload: Workload;
    // The name of the node that keeps its paired storage; undefined without
    // paired storage.
    storageNode: string | undefined;
    workloads: Client<typeof WorkloadsService>;
    onclose: () => void;
    onremoved: () => void;
  } = $props();

  const call = new Call(REMOVE_WORKLOAD);
  const running = $derived(runningOn(workload));
  let frame: ReturnType<typeof CallDialog>;
  let deleteData = $state(false);

  function remove(): void {
    void call.run(
      () => workloads.remove({ name: workload.name, deleteData }),
      () => {
        frame.close();
        onremoved();
      },
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}Remove <bdi>{workload.name}</bdi>?{/snippet}

  <p>
    Every node stops and removes it. It is running on {running}
    {running === 1 ? "node" : "nodes"} now.
  </p>
  {#if storageNode !== undefined}
    <label>
      <input type="checkbox" bind:checked={deleteData} disabled={call.running} />
      Also delete its stored data on <bdi>{storageNode}</bdi>
    </label>
  {/if}

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="button" class="danger" disabled={call.running} onclick={remove}>
      {call.running ? "Removing…" : "Remove"}
    </button>
  {/snippet}
</CallDialog>
