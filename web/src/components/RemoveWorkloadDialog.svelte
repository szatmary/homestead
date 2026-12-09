<!-- Removes a container: every node then stops it and removes it. It names
     the container and the number of nodes it runs on. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { Workload, WorkloadsService } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import { REMOVE_WORKLOAD } from "../lib/outcomes";
  import CallDialog from "./CallDialog.svelte";

  let {
    workload,
    workloads,
    onclose,
    onremoved,
  }: {
    workload: Workload;
    workloads: Client<typeof WorkloadsService>;
    onclose: () => void;
    onremoved: () => void;
  } = $props();

  const call = new Call(REMOVE_WORKLOAD);
  let frame: ReturnType<typeof CallDialog>;

  function remove(): void {
    void call.run(
      () => workloads.remove({ name: workload.name }),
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
    Every node stops and removes it: {workload.nodes.length}
    {workload.nodes.length === 1 ? "node" : "nodes"}.
  </p>

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="button" class="danger" disabled={call.running} onclick={remove}>
      {call.running ? "Removing…" : "Remove"}
    </button>
  {/snippet}
</CallDialog>
