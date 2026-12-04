<!-- The banner of one PENDING node: its name, its join code, and a button
     that opens the Approve dialog. -->
<script lang="ts">
  import type { HeldNode } from "../lib/state.svelte";

  let { node, onreview }: { node: HeldNode; onreview: () => void } = $props();
</script>

<div class="banner">
  <span aria-hidden="true">⚠</span>
  <p>Waiting for approval: <bdi class="name">{node.name}</bdi>, code <span class="code">{node.joinCode}</span></p>
  <button type="button" aria-label="Review {node.name}" onclick={onreview}>Review</button>
</div>

<style>
  .name {
    font-weight: 600;
  }

  .code {
    font-family: var(--mono);
    letter-spacing: 0.1em;
  }
</style>
