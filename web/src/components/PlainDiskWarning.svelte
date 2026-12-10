<!-- The warning a dialog that turns Store CA on gives for a node whose disk
     isn't encrypted (spec §7.5): nothing for an encrypted disk. A disk the
     node can't tell counts as not encrypted (spec §7.4). -->
<script lang="ts">
  import { DiskEncryption } from "../gen/homestead/v1/records_pb";

  let { encryption }: { encryption: DiskEncryption } = $props();
</script>

{#if encryption !== DiskEncryption.ENCRYPTED}
  <p class="warning">Its disk isn't encrypted: anyone who takes the disk can read them.</p>
{/if}

<style>
  .warning {
    color: var(--warn-text);
  }
</style>
