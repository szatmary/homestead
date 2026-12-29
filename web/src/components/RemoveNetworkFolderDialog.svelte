<!-- Asks before removing a network folder (public.proto, NetworkFoldersService.Remove). -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { NetworkFolder, NetworkFoldersService } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import { NETWORK_FOLDER_REMOVE } from "../lib/outcomes";
  import CallDialog from "./CallDialog.svelte";

  let {
    networkFolder,
    networkFolders,
    onclose,
  }: { networkFolder: NetworkFolder; networkFolders: Client<typeof NetworkFoldersService>; onclose: () => void } = $props();

  const call = new Call(NETWORK_FOLDER_REMOVE);
  let frame: ReturnType<typeof CallDialog>;

  function remove(): void {
    void call.run(
      () => networkFolders.remove({ id: networkFolder.id }),
      () => frame.close(),
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}Remove <bdi>{networkFolder.name}</bdi>?{/snippet}

  <p>Files in the folder stay</p>

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="button" class="danger" disabled={call.running} onclick={remove}>
      {call.running ? "Removing…" : "Remove"}
    </button>
  {/snippet}
</CallDialog>
