<!-- Asks before Homestead itself is updated on every node (public.proto,
     UpdatesService.Start). The call returns as the update begins. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { UpdatesService, UpdateStatus } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import { START_UPDATE } from "../lib/outcomes";
  import CallDialog from "./CallDialog.svelte";

  let {
    updates,
    version,
    onstarted,
    onclose,
  }: {
    updates: Client<typeof UpdatesService>;
    version: string; // the release to update to
    onstarted: (status: UpdateStatus | undefined) => void;
    onclose: () => void;
  } = $props();

  const call = new Call(START_UPDATE);
  let frame: ReturnType<typeof CallDialog>;

  function confirm(): void {
    void call.run(
      () => updates.start({ version }),
      (answer) => {
        onstarted(answer.status);
        frame.close();
      },
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}Update Homestead to <bdi>{version}</bdi>?{/snippet}

  <p>Every node, one at a time</p>
  <p>Containers keep running</p>
  <p>No automatic way back</p>

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="button" class="primary" disabled={call.running} onclick={confirm}>{call.running ? "Starting…" : "Update"}</button>
  {/snippet}
</CallDialog>
