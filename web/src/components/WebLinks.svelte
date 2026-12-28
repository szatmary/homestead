<!-- Links to the web pages a container serves on one node, as the server
     gives them: each opens in a tab of its own. -->
<script lang="ts">
  import type { WorkloadLink } from "../gen/homestead/v1/public_pb";

  let { links }: { links: readonly WorkloadLink[] } = $props();
</script>

{#each links as link (link.url)}
  <a href={link.url} target="_blank" rel="noopener"><bdi>{link.label}</bdi></a>{" "}
{/each}
