<!-- The login form: the one admin password (spec §15, "Setup and login"). -->
<script lang="ts">
  import { Code, type Client } from "@connectrpc/connect";
  import type { AuthService } from "../gen/homestead/v1/public_pb";
  import { Call, staleOn } from "../lib/call.svelte";
  import { LOGIN } from "../lib/outcomes";

  let {
    auth,
    note,
    onloggedin,
    onstale,
  }: {
    auth: Client<typeof AuthService>;
    note: string | null;
    onloggedin: () => void;
    onstale: () => void;
  } = $props();

  const uid = $props.id();
  const call = new Call(LOGIN);
  let password = $state("");

  function submit(event: SubmitEvent): void {
    event.preventDefault();
    // FailedPrecondition: no admin password is set, so no login is needed:
    // the cluster is open.
    void call.run(
      () => staleOn(Code.FailedPrecondition, () => auth.login({ password })),
      (answer) => (answer === "stale" ? onstale() : onloggedin()),
    );
  }
</script>

<main class="card">
  <h1>Log in to Homestead</h1>
  {#if note}<p class="note" role="status">{note}</p>{/if}
  <form onsubmit={submit}>
    <label for="{uid}-password">Password</label>
    <input id="{uid}-password" type="password" bind:value={password} autocomplete="current-password" required />
    {#if call.error}<p class="error" role="alert"><bdi>{call.error}</bdi></p>{/if}
    <div class="actions">
      <button type="submit" class="primary" disabled={call.running}>{call.running ? "Logging in…" : "Log in"}</button>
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
