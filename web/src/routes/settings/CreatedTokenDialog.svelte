<!-- Shows a new token's plaintext, the only time the API ever returns it
     (public.proto, TokenService.Create). The owner drops the plaintext when
     this dialog closes, however it closes, so it leaves the page's state and
     the DOM. -->
<script lang="ts">
  import { onMount } from "svelte";
  import { errorText } from "../../lib/outcomes";

  let { token, onclose }: { token: { name: string; plaintext: string }; onclose: () => void } = $props();

  const uid = $props.id();
  let dialog: HTMLDialogElement;
  let copyNote = $state<string | null>(null);

  onMount(() => dialog.showModal());

  async function copy(): Promise<void> {
    try {
      await navigator.clipboard.writeText(token.plaintext);
      copyNote = "Copied.";
    } catch (err) {
      copyNote = `Could not copy: ${errorText(err)}`;
    }
  }
</script>

<dialog bind:this={dialog} {onclose} aria-labelledby="{uid}-title">
  <h2 id="{uid}-title">Token <bdi>{token.name}</bdi> created</h2>
  <p>Copy it now. This is the only time it is shown.</p>
  <p class="secret"><code>{token.plaintext}</code></p>
  {#if copyNote}<p role="status">{copyNote}</p>{/if}
  <div class="actions">
    <button type="button" onclick={copy}>Copy</button>
    <button type="button" class="primary" onclick={() => dialog.close()}>Done</button>
  </div>
</dialog>

<style>
  .secret {
    padding: 0.5rem 0.75rem;
    background: var(--hover);
    border-radius: var(--radius);
    overflow-wrap: anywhere;
  }
</style>
