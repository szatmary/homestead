<!-- What a container's pages show while the view does not have it: Loading…
     until the first view arrives, then that no container has the name. -->
<script lang="ts">
  // loading: no view has arrived yet.
  let { loading, name }: { loading: boolean; name: string } = $props();
</script>

{#if loading}
  <p class="hint">Loading…</p>
{:else}
  <h1>No such container</h1>
  <p>No container called {name}</p>
  <p class="hint">It may have been removed.</p>
{/if}
