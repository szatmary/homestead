<!-- Asks before deleting an image's tag (public.proto, ImagesService.Remove).
     The space its image alone used is freed an hour after the last push. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { Image, ImagesService } from "../gen/homestead/v1/public_pb";
  import { Call } from "../lib/call.svelte";
  import { IMAGE_REMOVE } from "../lib/outcomes";
  import CallDialog from "./CallDialog.svelte";

  let {
    image,
    images,
    onclose,
    onremoved,
  }: { image: Image; images: Client<typeof ImagesService>; onclose: () => void; onremoved: () => void } = $props();

  const call = new Call(IMAGE_REMOVE);
  let frame: ReturnType<typeof CallDialog>;

  function remove(): void {
    void call.run(
      () => images.remove({ repository: image.repository, tag: image.tag }),
      () => {
        frame.close();
        onremoved();
      },
    );
  }
</script>

<CallDialog bind:this={frame} {call} {onclose}>
  {#snippet title()}Remove <bdi>{image.repository}:{image.tag}</bdi>?{/snippet}

  <p>Space freed an hour after the last push</p>

  {#snippet actions()}
    <button type="button" disabled={call.running} onclick={() => frame.close()}>Cancel</button>
    <button type="button" class="danger" disabled={call.running} onclick={remove}>
      {call.running ? "Removing…" : "Remove"}
    </button>
  {/snippet}
</CallDialog>
