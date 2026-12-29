<!-- Removes a container: every node then stops it and removes it. It names
     the container and the number of nodes running it. A container with
     Local or Cluster folders, or secrets, offers to delete them too: its
     folders on every node, and the secrets no other container and no recipe
     uses. Without the box ticked, they stay. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { WorkloadsService } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import { REMOVE_WORKLOAD } from "../lib/outcomes";
  import { runningOn } from "../lib/workload";
  import type { HeldWorkload } from "../lib/workloads.svelte";
  import CallDialog from "./CallDialog.svelte";

  let {
    workload,
    workloads,
    onclose,
    onremoved,
  }: {
    workload: HeldWorkload;
    workloads: Client<typeof WorkloadsService>;
    onclose: () => void;
    onremoved: () => void;
  } = $props();

  const call = new Call(REMOVE_WORKLOAD);
  const running = $derived(runningOn(workload));
  let frame: ReturnType<typeof CallDialog>;
  let deleteData = $state(false);
  const hasData = $derived(
    workload.fields.local.length > 0 ||
      workload.fields.cluster.length > 0 ||
      workload.fields.secretFiles.length > 0 ||
      workload.fields.environment.some((e) => e.secret !== ""),
  );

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
  {#if hasData}
    <label>
      <input type="checkbox" bind:checked={deleteData} disabled={call.running} />
      Also delete its folders and secrets
    </label>
  {/if}

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="button" class="danger" disabled={call.running} onclick={remove}>
      {call.running ? "Removing…" : "Remove"}
    </button>
  {/snippet}
</CallDialog>
