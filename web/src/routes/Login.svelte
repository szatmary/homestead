<!-- The login form: the one admin password (spec §15, "Setup and login"). -->
<script lang="ts">
  import { Code, type Client } from "@connectrpc/connect";
  import type { AuthService } from "../gen/homestead/v1/public_pb";
  import { errorText, type Meanings } from "../lib/api";

  let {
    auth,
    note,
    onloggedin,
  }: { auth: Client<typeof AuthService>; note: string | null; onloggedin: () => void } = $props();

  // public.proto: AuthService.Login's codes.
  const MEANINGS: Meanings = {
    [Code.PermissionDenied]: "Wrong password.",
    [Code.FailedPrecondition]:
      "No admin password is set yet. Set one with the setup code that homestead init or homestead reset-password printed.",
  };

  const uid = $props.id();
  let password = $state("");
  let busy = $state(false);
  let error = $state<string | null>(null);

  async function submit(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    busy = true;
    error = null;
    try {
      await auth.login({ password });
      onloggedin();
    } catch (err) {
      error = errorText(err, MEANINGS);
    } finally {
      busy = false;
    }
  }
</script>

<main class="card">
  <h1>Log in to Homestead</h1>
  {#if note}<p class="note" role="status">{note}</p>{/if}
  <form onsubmit={submit}>
    <label for="{uid}-password">Password</label>
    <input id="{uid}-password" type="password" bind:value={password} autocomplete="current-password" required />
    {#if error}<p class="error" role="alert"><bdi>{error}</bdi></p>{/if}
    <div class="actions">
      <button type="submit" class="primary" disabled={busy}>Log in</button>
    </div>
  </form>
  <p class="hint">
    Forgot the password? Run <code>homestead reset-password</code> on a leader-eligible node, then open this page again.
  </p>
</main>

<style>
  .note {
    padding: 0.5rem 0.75rem;
    background: var(--hover);
    border-radius: var(--radius);
  }
</style>
