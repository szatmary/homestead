<!-- Settings (spec §16): the cluster's certificates, API tokens, and the
     admin password, each a section of its own. -->
<script lang="ts">
  import type { Clients } from "../lib/api";
  import CaSection from "./settings/CaSection.svelte";
  import PasswordSection from "./settings/PasswordSection.svelte";
  import TokensSection from "./settings/TokensSection.svelte";

  let { clients, onsessionend }: { clients: Clients; onsessionend: (note: string) => void } = $props();
</script>

<h1>Settings</h1>
<CaSection cluster={clients.cluster} />
<TokensSection tokens={clients.tokens} />
<PasswordSection auth={clients.auth} {onsessionend} />
