<!-- Asks before removing a scheduled job (public.proto, JobsService.Remove). -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import CallDialog from "../../components/CallDialog.svelte";
  import type { JobsService } from "../../gen/homestead/v1/public_pb";
  import { Call } from "../../lib/call.svelte";

  let {
    name,
    jobs,
    onclose,
    onremoved,
  }: {
    name: string;
    jobs: Client<typeof JobsService>;
    onclose: () => void;
    onremoved: () => void;
  } = $props();

  const call = new Call();
  let frame: ReturnType<typeof CallDialog>;

  function remove(): void {
    void call.run(
      () => jobs.remove({ name }),
      () => {
        frame.close();
        onremoved();
      },
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}Remove <bdi>{name}</bdi>?{/snippet}

  <p>It runs no more.</p>

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="button" class="danger" disabled={call.running} onclick={remove}>
      {call.running ? "Removing…" : "Remove"}
    </button>
  {/snippet}
</CallDialog>
