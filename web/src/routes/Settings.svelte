<!-- Settings (spec §16): the cluster's certificates, API tokens, scheduled
     jobs, and the admin password, each a section of its own. A cluster with no password
     has none to change: its red banner sets one. -->
<script lang="ts">
  import type { Clients } from "../lib/api";
  import type { Session } from "../lib/call.svelte";
  import CaSection from "./settings/CaSection.svelte";
  import JobsSection from "./settings/JobsSection.svelte";
  import PasswordSection from "./settings/PasswordSection.svelte";
  import TokensSection from "./settings/TokensSection.svelte";

  let { clients, open, session }: { clients: Clients; open: boolean; session: Session } = $props();
</script>

<h1>Settings</h1>
<CaSection cluster={clients.cluster} />
<TokensSection tokens={clients.tokens} />
<JobsSection jobs={clients.jobs} />
{#if !open}<PasswordSection auth={clients.auth} {session} />{/if}
