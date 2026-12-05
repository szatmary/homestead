<!-- The red banner across the top of the page while the cluster has no admin
     password, and so is open to anyone who can reach it (public.proto,
     Access). Its button sets one. -->
<script lang="ts">
  import type { Client } from "@connectrpc/connect";
  import type { AuthService, SetupService } from "../gen/homestead/v1/public_pb";
  import SetPasswordDialog from "./SetPasswordDialog.svelte";

  let {
    setup,
    auth,
    onset,
    onstale,
  }: {
    setup: Client<typeof SetupService>;
    auth: Client<typeof AuthService>;
    onset: () => void;
    onstale: () => void;
  } = $props();

  let setting = $state(false);
</script>

<div class="open-banner" role="region" aria-label="No password">
  <p>No password is set: anyone who can reach this page can manage the cluster.</p>
  <button type="button" onclick={() => (setting = true)}>Set password</button>
</div>

{#if setting}
  <SetPasswordDialog {setup} {auth} onclose={() => (setting = false)} {onset} {onstale} />
{/if}

<style>
  /* One red in both colour schemes: white text needs a dark one. */
  .open-banner {
    --open-red: #b3261e;
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0.5rem 1rem;
    padding: 0.6rem 1rem;
    background: var(--open-red);
    color: #ffffff;
    font-weight: 600;
  }

  .open-banner p {
    flex: 1;
    margin: 0;
  }

  .open-banner button {
    border-color: #ffffff;
    background: #ffffff;
    color: var(--open-red);
    font-weight: 600;
  }

  .open-banner button:hover {
    background: #ffffff;
    filter: brightness(0.95);
  }
</style>
