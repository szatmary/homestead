<!-- Asks before removing a share (public.proto, SharesService.Remove). -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { Share, SharesService } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import { SHARE_REMOVE } from "../lib/outcomes";
  import CallDialog from "./CallDialog.svelte";

  let {
    share,
    shares,
    onclose,
  }: { share: Share; shares: Client<typeof SharesService>; onclose: () => void } = $props();

  const call = new Call(SHARE_REMOVE);
  let frame: ReturnType<typeof CallDialog>;

  function remove(): void {
    void call.run(
      () => shares.remove({ id: share.id }),
      () => frame.close(),
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}Remove <bdi>{share.name}</bdi>?{/snippet}

  <p>The files on the share stay.</p>

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="button" class="danger" disabled={call.running} onclick={remove}>
      {call.running ? "Removing…" : "Remove"}
    </button>
  {/snippet}
</CallDialog>
