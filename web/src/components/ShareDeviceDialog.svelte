<!-- Lets containers use a device a node lists, by a name they give in
     Device= (public.proto, NodesService.ShareDevice). The name starts as the
     device's kind. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import { untrack } from "svelte";
  import type { NodesService } from "../gen/homestead/v1/public_pb";
  import type { Device } from "../gen/homestead/v1/records_pb";
  import { Call } from "../lib/call.svelte";
  import { deviceNameFor } from "../lib/format";
  import CallDialog from "./CallDialog.svelte";

  let {
    nodeId,
    device,
    nodes,
    onclose,
  }: { nodeId: string; device: Device; nodes: Client<typeof NodesService>; onclose: () => void } = $props();

  const uid = $props.id();
  // Its error codes need no meaning of their own: the server's messages say
  // which name is taken and why a device is refused.
  const call = new Call();
  let frame: ReturnType<typeof CallDialog>;
  let name = $state(deviceNameFor(untrack(() => device.kind)));

  function share(event: SubmitEvent): void {
    event.preventDefault();
    void call.run(
      () => nodes.shareDevice({ nodeId, path: device.path, name }),
      () => frame.close(),
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}Use <bdi>{device.name}</bdi> in containers{/snippet}

  <form id="{uid}-form" onsubmit={share}>
    <label for="{uid}-name">Name</label>
    <input id="{uid}-name" bind:value={name} autocomplete="off" spellcheck="false" />
    <p class="hint">containers pick it by this name</p>
  </form>

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="submit" form="{uid}-form" class="primary" disabled={call.running}>
      {call.running ? "Using…" : "Use"}
    </button>
  {/snippet}
</CallDialog>
