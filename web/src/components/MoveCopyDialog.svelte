<!-- Moves a copy that waits for its node to another node (spec §5.4): the
     cluster places it as it places any copy, leaving that node out, and the
     node removes its old copy when it is back. It names the container and the
     node. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { WorkloadOnNode, WorkloadsService } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import { MOVE } from "../lib/outcomes";
  import CallDialog from "./CallDialog.svelte";

  let {
    name,
    on,
    workloads,
    onclose,
  }: {
    // The container, and its row on the node the copy waits for.
    name: string;
    on: WorkloadOnNode;
    workloads: Client<typeof WorkloadsService>;
    onclose: () => void;
  } = $props();

  const call = new Call(MOVE);
  let frame: ReturnType<typeof CallDialog>;

  function move(): void {
    void call.run(
      () => workloads.move({ name, nodeId: on.nodeId }),
      () => frame.close(),
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}Move <bdi>{name}</bdi>'s copy off <bdi>{on.nodeName}</bdi>?{/snippet}

  <p>
    The copy waiting for <bdi>{on.nodeName}</bdi> goes to another node, which the cluster picks.
    <bdi>{on.nodeName}</bdi> removes its copy when it is back.
  </p>

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="button" class="primary" disabled={call.running} onclick={move}>
      {call.running ? "Moving…" : "Move"}
    </button>
  {/snippet}
</CallDialog>
