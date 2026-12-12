<!-- Stops containers using a device: ends its share, and the containers that
     name it stop (public.proto, NodesService.UnshareDevice). -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import CallDialog from "./CallDialog.svelte";

  let {
    share,
    usedBy,
    nodes,
    onclose,
  }: {
    // The name it is shared under, and the containers that name it.
    share: string;
    usedBy: readonly string[];
    nodes: Client<typeof NodesService>;
    onclose: () => void;
  } = $props();

  const call = new Call();
  let frame: ReturnType<typeof CallDialog>;

  function unshare(): void {
    void call.run(
      () => nodes.unshareDevice({ name: share }),
      () => frame.close(),
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}Stop containers using <bdi>{share}</bdi>?{/snippet}

  {#if usedBy.length > 0}
    <p>Containers that use it stop: {usedBy.join(", ")}.</p>
  {/if}

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="button" class="danger" disabled={call.running} onclick={unshare}>
      {call.running ? "Stopping…" : "Stop"}
    </button>
  {/snippet}
</CallDialog>
