<!-- Asks before deleting old images (public.proto, ImagesService.ListOld):
     one or more on a node, or tags in the registry. -->
<script lang="ts">
  import { Call } from "../lib/call.svelte";
  import { OLD_IMAGES } from "../lib/outcomes";
  import CallDialog from "./CallDialog.svelte";

  let {
    names,
    from,
    note,
    remove,
    onclose,
  }: {
    names: string[]; // of the images
    from: string; // where they are
    note: string; // what deleting them costs
    remove: () => Promise<unknown>;
    onclose: () => void; // the dialog is closed, whatever was deleted
  } = $props();

  const call = new Call(OLD_IMAGES);
  let frame: ReturnType<typeof CallDialog>;

  function confirm(): void {
    void call.run(remove, () => frame.close());
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}
    Delete {#if names.length === 1}<bdi>{names[0]}</bdi>{:else}{names.length} images{/if} from <bdi>{from}</bdi>?
  {/snippet}

  {#if names.length > 1}
    <ul>
      {#each names as name}<li><bdi>{name}</bdi></li>{/each}
    </ul>
  {/if}
  <p>{note}</p>

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="button" class="danger" disabled={call.running} onclick={confirm}>
      {call.running ? "Deleting…" : "Delete"}
    </button>
  {/snippet}
</CallDialog>

<style>
  ul {
    max-height: 40vh;
    overflow: auto;
    padding-left: 1.25rem;
  }

  li {
    overflow-wrap: anywhere;
  }
</style>
