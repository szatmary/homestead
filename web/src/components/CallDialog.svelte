<!-- A modal dialog that makes a call. While the call is in flight the dialog
     cannot be dismissed: it refuses Escape, and if the browser closes it
     anyway (Chrome does, on a second Escape with no click between) it opens
     again. A click on the backdrop never closes a modal dialog. So the call's
     outcome is always shown: its error here, or what the owner shows of its
     answer. The parent hears onclose only when no call is in flight. A
     dialog whose calls change nothing, as a listing's, is leavable: it can
     be left while one is in flight, and its owner drops the answer. -->
<script lang="ts">
  import { onMount, type Snippet } from "svelte";
  import type { Call } from "../lib/call.svelte";

  let {
    call,
    onclose,
    title,
    children,
    actions,
    leavable = false,
  }: {
    call: Call;
    onclose: () => void;
    title: Snippet;
    children: Snippet;
    actions: Snippet;
    leavable?: boolean;
  } = $props();

  const uid = $props.id();
  let dialog: HTMLDialogElement;

  onMount(() => dialog.showModal());

  // For the owner's Cancel and Close buttons, and for an answer that needs
  // no more words.
  export function close(): void {
    dialog.close();
  }

  function refuseWhileRunning(event: Event): void {
    if (call.running && !leavable) event.preventDefault();
  }

  function closed(): void {
    if (call.running && !leavable) {
      dialog.showModal();
      return;
    }
    onclose();
  }
</script>

<dialog
  bind:this={dialog}
  oncancel={refuseWhileRunning}
  onclose={closed}
  aria-labelledby="{uid}-title"
  aria-busy={call.running}
>
  <h2 id="{uid}-title">{@render title()}</h2>
  {@render children()}
  {#if call.error}<p class="error" role="alert"><bdi>{call.error}</bdi></p>{/if}
  <div class="actions">{@render actions()}</div>
</dialog>
