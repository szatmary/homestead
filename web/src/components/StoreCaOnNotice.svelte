<!-- What turning a node's Store CA box on means (spec §7.5), as a dialog that
     turns it on says it: the node keeps the store and the key on its disk,
     and then, for a disk that isn't encrypted, the warning. A disk the node
     can't tell counts as not encrypted (spec §7.4). -->
<script lang="ts">
  import { DiskEncryption } from "../gen/homestead/v1/records_pb";
  import type { HeldNode } from "../lib/state.svelte";

  let { node }: { node: HeldNode } = $props();
</script>

<p><bdi>{node.name}</bdi> will keep a copy of the store and the key to the cluster's secrets on its disk.</p>
{#if node.diskEncryption !== DiskEncryption.ENCRYPTED}
  <p class="warning">Its disk isn't encrypted: anyone who takes the disk can read them.</p>
{/if}

<style>
  .warning {
    color: var(--warn-text);
  }
</style>
