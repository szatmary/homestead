<!-- An image's name, which breaks between its parts when it doesn't fit, and
     inside one only when that alone doesn't. -->
<script lang="ts">
  let { image }: { image: string } = $props();

  // Each part ends in its slash, or starts with its colon or at sign.
  const parts = $derived(image.split(/(?<=\/)|(?=[:@])/));
</script>

<bdi>{#each parts as part, i}{#if i > 0}<wbr />{/if}{part}{/each}</bdi>

<style>
  bdi {
    overflow-wrap: anywhere;
  }
</style>
