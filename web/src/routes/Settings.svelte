<!-- Settings (spec §16): the cluster's certificates, API tokens, and the
     admin password, each a section of its own. A cluster with no password
     has none to change: its red banner sets one. -->
<script lang="ts">
  import type { Clients } from "../lib/api";
  import CaSection from "./settings/CaSection.svelte";
  import PasswordSection from "./settings/PasswordSection.svelte";
  import TokensSection from "./settings/TokensSection.svelte";

  let {
    clients,
    open,
    onsessionend,
  }: { clients: Clients; open: boolean; onsessionend: (note: string) => void } = $props();
</script>

<h1>Settings</h1>
<CaSection cluster={clients.cluster} />
<TokensSection tokens={clients.tokens} />
{#if !open}<PasswordSection auth={clients.auth} {onsessionend} />{/if}
